package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.execution.RequestExecutionInterceptor;
import jforgame.socket.core.session.IdSession;

import java.util.concurrent.atomic.AtomicLong;

/**
 * A before-execution interceptor that rejects {@link SampleRequest}s whose
 * mode is {@code reject}, simulating an authentication/authorization gate.
 */
public class ModeRejectInterceptor implements RequestExecutionInterceptor {

    private final AtomicLong rejectCount = new AtomicLong();
    private final AtomicLong passedCount = new AtomicLong();

    @Override
    public boolean beforeExecute(IdSession session, RequestContext context) {
        Object request = context.getRequest();
        if (request instanceof SampleRequest && "reject".equals(((SampleRequest) request).getMode())) {
            rejectCount.incrementAndGet();
            return false;
        }
        passedCount.incrementAndGet();
        return true;
    }

    public long getRejectCount() {
        return rejectCount.get();
    }

    public long getPassedCount() {
        return passedCount.get();
    }
}
