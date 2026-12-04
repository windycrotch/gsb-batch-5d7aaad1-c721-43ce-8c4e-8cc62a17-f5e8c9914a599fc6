package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.ChainedMessageDispatcher;
import jforgame.socket.core.session.IdSession;

/**
 * Concrete {@link ChainedMessageDispatcher} for tests: the chain behavior is
 * inherited, while the session lifecycle callbacks are no-ops.
 */
public class TestChainDispatcher extends ChainedMessageDispatcher {

    @Override
    public void onSessionCreated(IdSession session) {
        // no-op in tests
    }

    @Override
    public void onSessionClosed(IdSession session) {
        // no-op in tests
    }
}
