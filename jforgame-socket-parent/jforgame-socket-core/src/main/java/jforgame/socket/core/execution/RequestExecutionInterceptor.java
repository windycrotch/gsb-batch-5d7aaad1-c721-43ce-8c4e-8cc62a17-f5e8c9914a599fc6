package jforgame.socket.core.execution;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.session.IdSession;

/**
 * Request execution interceptor.
 * Used to extend the execution process of a request in the business thread, can add logging, monitoring, authentication before and after method calls,
 * or handle exceptions uniformly.
 *
 * @since 4.0.0
 */
public interface RequestExecutionInterceptor {

    /**
     * Callback before request method execution.
     *
     * @param session        socket session
     * @param requestContext request context
     * @return {@code true} means the request can be processed, {@code false} means the request is rejected
     */
    default boolean beforeExecute(IdSession session, RequestContext requestContext) {
        return true;
    }

    /**
     * Terminal finalization callback for a request.
     * <p>
     * This method is guaranteed to be invoked <b>exactly once</b> for every
     * request that enters {@code RequestProcessor}, regardless of which
     * terminal state the request reaches:
     * </p>
     * <ul>
     *     <li>controller returned a non-null response and it has been sent
     *         ({@link jforgame.socket.core.dispatch.RequestOutcome#RESPONSE_SENT});</li>
     *     <li>controller returned {@code null}/void
     *         ({@link jforgame.socket.core.dispatch.RequestOutcome#NO_RESPONSE});</li>
     *     <li>a {@link #beforeExecute} interceptor rejected the request
     *         ({@link jforgame.socket.core.dispatch.RequestOutcome#REJECTED});</li>
     *     <li>the controller, response sending or a lifecycle callback threw
     *         ({@link jforgame.socket.core.dispatch.RequestOutcome#EXECUTION_FAILED}).</li>
     * </ul>
     * <p>
     * On the success path the response has already been written back before this
     * callback runs. On the failure path {@link #handleException} has already
     * observed the error. Use this callback to release per-request resources or
     * temporary state attached to the session. The framework isolates exceptions
     * thrown by one interceptor's finalization so that every interceptor and
     * every completion listener still runs.
     * </p>
     * <p>
     * The terminal outcome and the error (if any) are available through
     * {@link RequestContext#getOutcome()} and {@link RequestContext#getError()}.
     * Implementations must be thread-safe when the same interceptor instance is
     * shared by concurrent requests.
     * </p>
     *
     * @param session        socket session
     * @param requestContext request context
     */
    default void afterExecute(IdSession session, RequestContext requestContext) {
    }

    /**
     * Handles exceptions thrown during execution.
     *
     * @param session        socket session
     * @param requestContext request context
     * @param throwable      exception object
     * @return {@code true} means the exception has been handled, framework will not print default error logs
     */
    default boolean handleException(IdSession session, RequestContext requestContext, Throwable throwable) {
        return false;
    }
}
