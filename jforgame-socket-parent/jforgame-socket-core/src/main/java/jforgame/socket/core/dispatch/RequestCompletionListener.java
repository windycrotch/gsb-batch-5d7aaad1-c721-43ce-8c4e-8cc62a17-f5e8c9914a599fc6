package jforgame.socket.core.dispatch;

import jforgame.socket.core.session.IdSession;

/**
 * Observer of the deterministic terminal state of a {@link RequestContext}.
 * <p>
 * A listener is invoked exactly once for a request, regardless of which terminal
 * state the request reached (normal response, empty return, rejection, execution
 * failure or dispatch-chain failure). Implementations may use this callback to
 * release per-request or session-bound temporary state, record metrics or
 * forward the terminal result to external observers.
 * </p>
 * <p>
 * Listeners are invoked on the thread that finalizes the request (a business
 * thread for processor outcomes, the network IO thread for chain failures),
 * so implementations must be thread-safe when the same listener instance is
 * shared across concurrent requests.
 * </p>
 *
 * @see RequestContext#addCompletionListener(RequestCompletionListener)
 * @since 5.0.0
 */
@FunctionalInterface
public interface RequestCompletionListener {

    /**
     * Called exactly once when the request reaches its terminal state.
     *
     * @param session  the socket session the request belonged to
     * @param context  the request context, whose {@link RequestContext#getOutcome()}
     *                 and {@link RequestContext#getError()} describe the terminal state
     * @param outcome  the terminal outcome
     */
    void onCompleted(IdSession session, RequestContext context, RequestOutcome outcome) throws Exception;
}
