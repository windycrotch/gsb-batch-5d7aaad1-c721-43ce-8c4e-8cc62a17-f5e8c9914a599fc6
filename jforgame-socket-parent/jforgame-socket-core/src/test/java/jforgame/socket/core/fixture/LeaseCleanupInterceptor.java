package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.execution.RequestExecutionInterceptor;
import jforgame.socket.core.session.IdSession;

import java.util.Collections;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Simulates the business cleanup interceptor described in the incident:
 * before the controller runs it attaches a per-request temporary lease to the
 * session, and the guaranteed {@code afterExecute} terminal callback releases
 * exactly that lease.
 * <p>
 * The lease key is unique per request and stored on the context, so concurrent
 * requests on the same session never release each other's state. All counters
 * are atomic and the recorded context set is concurrent, making the interceptor
 * safe to share across business threads.
 * </p>
 */
public class LeaseCleanupInterceptor implements RequestExecutionInterceptor {

    public static final String LEASE_KEY_ATTR = "test.leaseKey";
    public static final String CLEANED_ATTR = "test.cleaned";

    private final AtomicLong beforeCount = new AtomicLong();
    private final AtomicLong afterCount = new AtomicLong();
    private final AtomicLong leaseSeq = new AtomicLong();

    /** Contexts whose afterExecute has run; used to assert exactly-once cleanup. */
    private final Set<RequestContext> cleanedContexts = Collections.newSetFromMap(new ConcurrentHashMap<RequestContext, Boolean>());

    @Override
    public boolean beforeExecute(IdSession session, RequestContext context) {
        beforeCount.incrementAndGet();
        long seq = leaseSeq.incrementAndGet();
        String leaseKey = "TEMP_LEASE_" + seq;
        context.setAttribute(LEASE_KEY_ATTR, leaseKey);
        session.setAttribute(leaseKey, new LeaseToken(seq, Thread.currentThread().getName()));
        return true;
    }

    @Override
    public void afterExecute(IdSession session, RequestContext context) {
        afterCount.incrementAndGet();
        cleanedContexts.add(context);
        String leaseKey = context.getAttribute(LEASE_KEY_ATTR, String.class);
        if (leaseKey != null) {
            session.removeAttribute(leaseKey);
        }
        context.setAttribute(CLEANED_ATTR, Boolean.TRUE);
        // Expose the terminal outcome for assertions.
        context.setAttribute("test.outcome", context.getOutcome());
    }

    public long getBeforeCount() {
        return beforeCount.get();
    }

    public long getAfterCount() {
        return afterCount.get();
    }

    public Set<RequestContext> getCleanedContexts() {
        return cleanedContexts;
    }

    /** Session-bound temporary state token. */
    public static final class LeaseToken {
        private final long seq;
        private final String threadName;

        public LeaseToken(long seq, String threadName) {
            this.seq = seq;
            this.threadName = threadName;
        }

        public long getSeq() {
            return seq;
        }

        public String getThreadName() {
            return threadName;
        }
    }
}
