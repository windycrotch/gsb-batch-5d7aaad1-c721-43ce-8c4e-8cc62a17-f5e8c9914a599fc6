package jforgame.socket.core.fixture;

import jforgame.socket.core.protocol.annotation.MessageRoute;
import jforgame.socket.core.protocol.annotation.RequestHandler;
import jforgame.socket.core.session.IdSession;

import java.util.concurrent.atomic.AtomicLong;

/**
 * Self-made controller driving the four terminal branches in tests.
 * <p>
 * It also records every invocation so tests can prove the controller still
 * runs for follow-up requests after a previous exception.
 * </p>
 */
@MessageRoute
public class SampleController {

    public static final String BOOM_MESSAGE = "sample controller boom";

    private final AtomicLong invokeCount = new AtomicLong();

    private volatile IdSession lastSession;

    public long getInvokeCount() {
        return invokeCount.get();
    }

    public IdSession getLastSession() {
        return lastSession;
    }

    @RequestHandler
    public SampleResponse echo(IdSession session, int index, SampleRequest request) {
        invokeCount.incrementAndGet();
        lastSession = session;

        String mode = request.getMode() == null ? "normal" : request.getMode();
        if ("boom".equals(mode)) {
            throw new IllegalStateException(BOOM_MESSAGE + ", seq=" + request.getSeq());
        }
        if ("empty".equals(mode)) {
            return null;
        }
        // "reject" never reaches the controller because the reject interceptor
        // stops the before-chain; any other mode behaves as a normal request.
        SampleResponse response = new SampleResponse();
        response.setEcho("echo:mode=" + mode + ",index=" + index + ",seq=" + request.getSeq());
        return response;
    }

    @RequestHandler
    public void voidHandle(IdSession session, int index, VoidRequest request) {
        invokeCount.incrementAndGet();
        lastSession = session;
        // Explicit void controller: no return value, no response packet.
    }
}
