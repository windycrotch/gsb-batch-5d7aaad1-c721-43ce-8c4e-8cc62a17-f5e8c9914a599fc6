package jforgame.socket.core.execution;

import jforgame.commons.reflection.MethodCaller;
import jforgame.commons.reflection.MethodHandleUtils;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.session.IdSession;
import jforgame.socket.core.protocol.message.MessageHeader;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * Request processor that executes preprocessed requests on business threads.
 * <p>
 * Tasks submitted by {@link jforgame.socket.core.dispatch.RequestScheduler} invoke this processor on
 * a business thread. It runs before-execution interceptors, invokes the handler,
 * sends any non-null response, and finally performs the guaranteed terminal
 * finalization. This flow runs synchronously on the calling thread. The processor
 * does not select threads, create tasks, or enqueue work; callers must invoke it
 * on a business thread to avoid blocking the network IO thread.
 * </p>
 *
 * <h2>Deterministic terminal state and exactly-once finalization</h2>
 * Every request reaching {@link #process(IdSession, RequestContext)} ends in
 * exactly one {@link RequestOutcome}:
 * <ol>
 *     <li>{@link RequestOutcome#RESPONSE_SENT} - controller returned a non-null
 *     response and the response sender accepted it;</li>
 *     <li>{@link RequestOutcome#NO_RESPONSE} - controller returned {@code null}
 *     or is {@code void};</li>
 *     <li>{@link RequestOutcome#REJECTED} - a before-execution interceptor
 *     returned {@code false};</li>
 *     <li>{@link RequestOutcome#EXECUTION_FAILED} - controller invocation,
 *     response sending or lifecycle code threw.</li>
 * </ol>
 * For every outcome the {@code afterExecute} finalization callbacks of all
 * interceptors run exactly once, followed by the context's completion listeners.
 * The one-shot guard lives on the {@link RequestContext}, so a request can never
 * be finalized (cleaned up) twice even if process is re-entered for the same
 * context. Exceptions from cleanup callbacks are isolated and logged.
 * </p>
 * <p>
 * A controller exception never closes the session: the error is stored on the
 * context, offered to {@link RequestExecutionInterceptor#handleException}
 * observers and, when unhandled, logged at error level. The session and its
 * channel stay usable for subsequent requests.
 * </p>
 * <p>
 * Instances may be shared across schedulers and threads. Injected interceptors
 * and response senders must support concurrent calls; all per-request state is
 * carried by the distinct {@link RequestContext}.
 * </p>
 *
 * @since 4.0.0
 */
public final class RequestProcessor {

    private static final Logger logger = LoggerFactory.getLogger(RequestProcessor.class);

    private final RequestResponseSender responseSender;

    private final RequestExecutionInterceptor[] interceptors;

    public RequestProcessor(RequestResponseSender responseSender, RequestExecutionInterceptor... interceptors) {
        this.responseSender = responseSender;
        this.interceptors = interceptors == null ? new RequestExecutionInterceptor[0] : interceptors.clone();
    }

    /**
     * Processes a request synchronously on the current business thread. This method does not switch threads
     * and should be invoked by a task submitted by the scheduler.
     * <p>
     * This method never throws for a request-level failure: controller and
     * lifecycle exceptions are captured into the context, observed through
     * exception interceptors/logging and converted into the
     * {@link RequestOutcome#EXECUTION_FAILED} terminal state. The only way this
     * method can throw is an irrecoverable framework setup error (for example a
     * missing method executor), which indicates a wiring bug rather than a
     * request problem.
     * </p>
     *
     * @param session        socket session
     * @param requestContext request context with routing and method argument binding already completed
     */
    public void process(IdSession session, RequestContext requestContext) {
        RequestOutcome outcome;
        try {
            outcome = executeRequest(session, requestContext);
        } catch (Throwable e) {
            // Controller reflection failure, response-send failure or a before
            // interceptor failure all land here. Record and observe the error;
            // the session is intentionally not closed.
            requestContext.setError(e);
            outcome = RequestOutcome.EXECUTION_FAILED;
            observeException(session, requestContext, e);
        }

        finalizeOnce(session, requestContext, outcome);
    }

    /**
     * Runs the before-interceptor chain, invokes the controller and sends the
     * response. Returns the success-path terminal outcome. Any failure is
     * propagated to {@link #process} for centralized error handling.
     */
    private RequestOutcome executeRequest(IdSession session, RequestContext requestContext) throws Throwable {
        for (RequestExecutionInterceptor interceptor : interceptors) {
            boolean allowed = interceptor.beforeExecute(session, requestContext);
            if (!allowed) {
                // Explicit rejection is a normal terminal state, not an error.
                return RequestOutcome.REJECTED;
            }
        }

        MethodCaller methodCaller = MethodHandleUtils.getCaller(requestContext.getMethodExecutor().getMethod());
        Object response = methodCaller.invoke(requestContext.getMethodExecutor().getHandler(),
                requestContext.getParams());
        if (response != null) {
            requestContext.setResponse(response);
            responseSender.send(session, requestContext);
            return RequestOutcome.RESPONSE_SENT;
        }
        return RequestOutcome.NO_RESPONSE;
    }

    /**
     * Offers the exception to interceptors in order. The first interceptor
     * returning {@code true} claims the exception (framework suppresses its
     * default error log). Exceptions thrown by an exception handler are logged
     * and the chain continues. Returns whether any interceptor handled it.
     */
    private boolean observeException(IdSession session, RequestContext requestContext, Throwable throwable) {
        for (RequestExecutionInterceptor interceptor : interceptors) {
            try {
                if (interceptor.handleException(session, requestContext, throwable)) {
                    return true;
                }
            } catch (Throwable ex) {
                logger.error("request execution interceptor [{}] handleException failed",
                        interceptor.getClass().getName(), ex);
            }
        }
        MessageHeader header = requestContext.getHeader();
        logger.error("request execution failed and was not handled by any interceptor, cmd={}, index={}",
                header == null ? null : header.getCmd(),
                header == null ? null : header.getIndex(),
                throwable);
        return false;
    }

    /**
     * Performs the one-shot terminal finalization: guaranteed {@code afterExecute}
     * cleanup for every interceptor and then context completion listeners.
     * The context CAS guard makes this idempotent for the same request.
     */
    private void finalizeOnce(IdSession session, RequestContext requestContext, RequestOutcome outcome) {
        if (!requestContext.markFinalized(outcome)) {
            logger.warn("request already finalized, skip duplicate finalization, outcome={}",
                    requestContext.getOutcome());
            return;
        }

        // Guaranteed cleanup phase: every interceptor's terminal callback runs
        // exactly once, isolation per interceptor so one failing cleanup cannot
        // prevent the others from releasing their state.
        for (RequestExecutionInterceptor interceptor : interceptors) {
            try {
                interceptor.afterExecute(session, requestContext);
            } catch (Throwable t) {
                logger.error("request execution interceptor [{}] afterExecute finalization failed",
                        interceptor.getClass().getName(), t);
            }
        }

        requestContext.notifyCompletion(session);
    }
}
