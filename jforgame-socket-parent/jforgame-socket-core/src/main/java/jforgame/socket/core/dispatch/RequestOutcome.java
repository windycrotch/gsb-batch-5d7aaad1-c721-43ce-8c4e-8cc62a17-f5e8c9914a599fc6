package jforgame.socket.core.dispatch;

/**
 * Deterministic terminal state of a client request.
 * <p>
 * Every request that enters the dispatch/execution chain must reach exactly one
 * of these states, and the framework finalizes the request exactly once based
 * on it. The outcome is observable from execution interceptors
 * ({@code afterExecute}) and {@link RequestCompletionListener}s via
 * {@link RequestContext#getOutcome()}.
 *
 * @since 5.0.0
 */
public enum RequestOutcome {

    /**
     * The controller method returned a non-null response and the response
     * sender accepted it for writing back to the client.
     */
    RESPONSE_SENT("controller returned a response and it was handed to the response sender"),

    /**
     * The controller method returned {@code null} (or is a {@code void}
     * method), so no response packet is produced.
     */
    NO_RESPONSE("controller returned null/void, no response packet"),

    /**
     * The request was rejected by a {@code RequestExecutionInterceptor#beforeExecute}
     * returning {@code false} on the business thread.
     */
    REJECTED("rejected by a before-execution interceptor"),

    /**
     * The controller invocation, response sending or a lifecycle callback threw
     * an exception. The session is kept alive and the error is observed and logged.
     */
    EXECUTION_FAILED("request execution failed with an exception"),

    /**
     * A {@link IoMessageFilter} on the IO-thread dispatch chain returned
     * {@code false} and explicitly stopped chain propagation before the request
     * was scheduled to business processing.
     */
    DISPATCH_REJECTED("rejected by an io-message filter on the dispatch chain"),

    /**
     * A {@link IoMessageFilter} on the IO-thread dispatch chain threw an
     * exception. Remaining filters are skipped, the error is logged and the
     * session remains usable.
     */
    DISPATCH_FAILED("dispatch chain filter threw an exception");

    private final String description;

    RequestOutcome(String description) {
        this.description = description;
    }

    public String getDescription() {
        return description;
    }
}
