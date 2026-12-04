package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.execution.RequestExecutionInterceptor;
import jforgame.socket.core.session.IdSession;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Observes every execution exception offered to the interceptor chain and
 * records it for assertions. Returns {@code false} so the framework also emits
 * its default error log (the exception must never be silently swallowed).
 */
public class RecordingExceptionInterceptor implements RequestExecutionInterceptor {

    private final List<Throwable> errors = Collections.synchronizedList(new ArrayList<Throwable>());
    private final AtomicLong handleCount = new AtomicLong();

    @Override
    public boolean handleException(IdSession session, RequestContext context, Throwable throwable) {
        handleCount.incrementAndGet();
        errors.add(throwable);
        return false;
    }

    public List<Throwable> getErrors() {
        return errors;
    }

    public long getHandleCount() {
        return handleCount.get();
    }
}
