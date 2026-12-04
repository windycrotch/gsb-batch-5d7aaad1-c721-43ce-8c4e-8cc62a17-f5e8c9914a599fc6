package jforgame.socket.core.dispatch;


import jforgame.socket.core.protocol.message.MessageHeader;
import jforgame.socket.core.registry.MessageExecutor;
import jforgame.socket.core.session.IdSession;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * For each client request, there is a context for framework execution during its lifecycle.
 * <p>
 * Besides routing and argument-binding data, the context carries the request's
 * {@link RequestOutcome terminal state} and a one-shot finalization guard. The
 * dispatch chain and {@code RequestProcessor} coordinate through
 * {@link #markFinalized(RequestOutcome)} so that every request reaches a
 * deterministic terminal state and completion listeners are notified exactly once.
 * </p>
 */
public class RequestContext {

    private static final Logger logger = LoggerFactory.getLogger(RequestContext.class);

    private IdSession session;

    /**
     * Message executor
     */
    private MessageExecutor methodExecutor;

    /**
     * Request message packet
     * @see jforgame.socket.core.protocol.message.Message
     */
    private Object request;

    /**
     * Message header corresponding to the request
     */
    private MessageHeader header;

    /**
     * Actual parameters passed to the message executor
     */
    private Object[] params;

    /**
     * Exception encountered during processing
     */
    private Throwable error;

    /**
     * Corresponding processing result (can be null)
     */
    private Object response;

    /**
     * Extended attributes
     */
    private Map<String, Object> attributes;

    /**
     * Deterministic terminal outcome of this request; null until finalization starts.
     */
    private volatile RequestOutcome outcome;

    /**
     * One-shot guard ensuring the request is finalized (and listeners notified) at most once.
     */
    private final AtomicBoolean finalizedGuard = new AtomicBoolean(false);

    /**
     * Terminal observers invoked exactly once after the request reaches its outcome.
     */
    private final List<RequestCompletionListener> completionListeners = new CopyOnWriteArrayList<>();

    public IdSession getSession() {
        return session;
    }

    public void setSession(IdSession session) {
        this.session = session;
    }

    public MessageExecutor getMethodExecutor() {
        return methodExecutor;
    }

    public void setMethodExecutor(MessageExecutor methodExecutor) {
        this.methodExecutor = methodExecutor;
    }

    public Object[] getParams() {
        return params;
    }

    public void setParams(Object[] params) {
        this.params = params;
    }

    public Object getRequest() {
        return request;
    }

    public void setRequest(Object request) {
        this.request = request;
    }

    public MessageHeader getHeader() {
        return header;
    }

    public void setHeader(MessageHeader header) {
        this.header = header;
    }

    public Throwable getError() {
        return error;
    }

    public void setError(Throwable error) {
        this.error = error;
    }

    public Object getResponse() {
        return response;
    }

    public void setResponse(Object response) {
        this.response = response;
    }

    public void setAttribute(String key, Object value) {
        if (attributes == null) {
            attributes = new HashMap<>();
        }
        attributes.put(key, value);
    }

    public Object getAttribute(String key) {
        return attributes == null ? null : attributes.get(key);
    }

    public <T> T getAttribute(String key, Class<T> type) {
        Object val = getAttribute(key);
        return val == null ? null : type.cast(val);
    }

    /**
     * @return the terminal outcome of this request, or {@code null} if it has not been finalized yet
     */
    public RequestOutcome getOutcome() {
        return outcome;
    }

    /**
     * @return {@code true} if the request has already entered its one-shot finalization phase
     */
    public boolean isFinalized() {
        return finalizedGuard.get();
    }

    /**
     * Marks the request as finalized with the given outcome.
     * <p>
     * The transition is atomic and happens at most once per context. The first
     * caller wins and is responsible for running the finalization fan-out
     * (interceptor cleanup and {@link #notifyCompletion(IdSession)}). Later
     * calls return {@code false} so a request can never be cleaned up twice.
     * </p>
     *
     * @param terminalOutcome the deterministic terminal state
     * @return {@code true} if this call performed the terminal transition; {@code false} if already finalized
     */
    public boolean markFinalized(RequestOutcome terminalOutcome) {
        if (terminalOutcome == null) {
            throw new IllegalArgumentException("terminalOutcome must not be null");
        }
        if (finalizedGuard.compareAndSet(false, true)) {
            this.outcome = terminalOutcome;
            return true;
        }
        return false;
    }

    /**
     * Registers a terminal completion listener. Listeners may be registered
     * before the request is dispatched (for example by tests or framework
     * wiring); registration after finalization has no effect on this request.
     *
     * @param listener terminal observer
     */
    public void addCompletionListener(RequestCompletionListener listener) {
        if (listener != null) {
            completionListeners.add(listener);
        }
    }

    /**
     * Invokes all registered completion listeners exactly once. Each listener
     * is isolated: a failure in one listener is logged and does not prevent
     * the remaining listeners from running.
     *
     * @param session the session associated with the request
     */
    public void notifyCompletion(IdSession session) {
        for (RequestCompletionListener listener : completionListeners) {
            try {
                listener.onCompleted(session, this, outcome);
            } catch (Throwable t) {
                logger.error("request completion listener [{}] failed, outcome={}",
                        listener.getClass().getName(), outcome, t);
            }
        }
    }
}
