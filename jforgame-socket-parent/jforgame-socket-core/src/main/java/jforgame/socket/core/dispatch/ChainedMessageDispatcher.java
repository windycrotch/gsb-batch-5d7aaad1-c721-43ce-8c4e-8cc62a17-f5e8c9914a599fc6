package jforgame.socket.core.dispatch;

import jforgame.socket.core.session.IdSession;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

import java.util.ArrayList;
import java.util.List;

/**
 * This class provides a skeletal implementation of {@link SocketIoDispatcher}.
 * It enhances the {@link SocketIoDispatcher#dispatch(IdSession, RequestContext)} method in a chain pattern.
 * Each ChainedMessageDispatcher may have multiple message handler nodes.
 * When a message is passed to a message handler, the handler can choose to pass the message to the next node or stop the message propagation.
 *
 * <h2>Terminal-state guarantee on the IO chain</h2>
 * The chain never lets a filter failure escape into the Netty/Mina exception
 * path and never closes the session because of a request-level filter error:
 * <ul>
 *     <li>a filter returning {@code false} stops propagation and the request
 *     reaches {@link RequestOutcome#DISPATCH_REJECTED};</li>
 *     <li>a filter throwing is logged with the exception, the request reaches
 *     {@link RequestOutcome#DISPATCH_FAILED}, remaining filters are skipped,
 *     and completion listeners are notified exactly once.</li>
 * </ul>
 * The session remains usable for subsequent requests after either terminal case.
 *
 * @see IoMessageFilter#filter(IdSession, RequestContext)
 */
public abstract class ChainedMessageDispatcher implements SocketIoDispatcher {

    protected Logger logger = LoggerFactory.getLogger(getClass());

    /**
     * Chain of message handlers
     * Iterates through handlers in the chain, stops and returns if any handler returns false
     */
    protected List<IoMessageFilter> dispatchChain = new ArrayList<>();

    /**
     * Adds a message filter to the end of the current chain
     * @param filter message handler
     */
    public void addIoFilter(IoMessageFilter filter) {
        this.dispatchChain.add(filter);
    }

    @Override
    public void dispatch(IdSession session, RequestContext context) {
        for (IoMessageFilter ioMessageFilter : dispatchChain) {
            boolean passed;
            try {
                passed = ioMessageFilter.filter(session, context);
            } catch (Throwable e) {
                // A filter failure must terminate THIS request only: record the
                // error, mark the terminal state, notify finalizers and stop the
                // chain. The session/channel is intentionally left open and the
                // exception is logged (observable), never silently swallowed.
                context.setError(e);
                logger.error("io message filter [{}] threw while dispatching request, "
                                + "remaining filters skipped, session kept alive",
                        ioMessageFilter.getClass().getName(), e);
                terminateChainRequest(session, context, RequestOutcome.DISPATCH_FAILED);
                return;
            }

            if (!passed) {
                logger.debug("io message filter [{}] rejected the request, chain stopped",
                        ioMessageFilter.getClass().getName());
                terminateChainRequest(session, context, RequestOutcome.DISPATCH_REJECTED);
                return;
            }
        }
    }

    /**
     * Transitions the context to its chain-level terminal outcome exactly once
     * and notifies completion listeners. If the context was already finalized
     * (for example by a downstream component), this is a no-op.
     */
    private void terminateChainRequest(IdSession session, RequestContext context, RequestOutcome outcome) {
        if (context.markFinalized(outcome)) {
            context.notifyCompletion(session);
        }
    }

    @Override
    public void exceptionCaught(IdSession session, Throwable cause) {
        logger.error("socket dispatcher caught an IO-layer exception on session {}",
                session == null ? null : session.getId(), cause);
    }

}
