package jforgame.socket.netty;

import jforgame.socket.core.dispatch.ChainedMessageDispatcher;
import jforgame.socket.core.dispatch.PreprocessingIoMessageFilter;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestScheduler;
import jforgame.socket.core.execution.RequestExecutionInterceptor;
import jforgame.socket.core.protocol.annotation.RequestHandler;
import jforgame.socket.core.registry.MessageHandlerRegister;
import jforgame.socket.core.protocol.message.MessageFactory;
import jforgame.socket.core.session.IdSession;

import java.util.Collections;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Shared self-made fixtures for the Netty pipeline/loopback tests:
 * controller driving the four branches, cleanup/reject/error interceptors,
 * and a factory assembling the real preprocessing filter plus a scheduler filter.
 */
public final class NettyTestFixtures {

    private NettyTestFixtures() {
    }

    /** Controller whose {@code mode} drives normal/empty/reject-pre/boom branches. */
    public static class Controller {
        public final AtomicLong invokeCount = new AtomicLong();

        @RequestHandler
        public NettyRes handle(IdSession session, int index, NettyReq request) {
            invokeCount.incrementAndGet();
            String mode = request.getMode();
            if ("boom".equals(mode)) {
                throw new IllegalStateException("netty fixture boom seq=" + request.getSeq());
            }
            if ("empty".equals(mode)) {
                return null;
            }
            return new NettyRes("echo:mode=" + mode + ",seq=" + request.getSeq() + ",index=" + index);
        }
    }

    /**
     * Per-request session lease cleanup: beforeExecute attaches a unique
     * {@code TEMP_LEASE_<n>} attribute; afterExecute (guaranteed once) removes
     * it and counts finalizations, optionally releasing a latch.
     */
    public static class LeaseInterceptor implements RequestExecutionInterceptor {
        public final AtomicLong beforeCount = new AtomicLong();
        public final AtomicLong afterCount = new AtomicLong();
        public final Set<RequestContext> cleanedContexts = Collections.newSetFromMap(
                new ConcurrentHashMap<RequestContext, Boolean>());
        private final AtomicLong leaseSeq = new AtomicLong();
        private final CountDownLatch allCleaned;

        public LeaseInterceptor() {
            this(null);
        }

        public LeaseInterceptor(CountDownLatch allCleaned) {
            this.allCleaned = allCleaned;
        }

        @Override
        public boolean beforeExecute(IdSession session, RequestContext context) {
            beforeCount.incrementAndGet();
            String key = "TEMP_LEASE_" + leaseSeq.incrementAndGet();
            context.setAttribute("leaseKey", key);
            session.setAttribute(key, key);
            return true;
        }

        @Override
        public void afterExecute(IdSession session, RequestContext context) {
            afterCount.incrementAndGet();
            cleanedContexts.add(context);
            Object key = context.getAttribute("leaseKey");
            if (key != null) {
                session.removeAttribute((String) key);
            }
            if (allCleaned != null) {
                allCleaned.countDown();
            }
        }
    }

    /** Rejects NettyReq with mode {@code reject}. */
    public static class RejectInterceptor implements RequestExecutionInterceptor {
        public final AtomicLong rejectCount = new AtomicLong();

        @Override
        public boolean beforeExecute(IdSession session, RequestContext context) {
            Object request = context.getRequest();
            if (request instanceof NettyReq && "reject".equals(((NettyReq) request).getMode())) {
                rejectCount.incrementAndGet();
                return false;
            }
            return true;
        }
    }

    /** Records exceptions and returns false so the framework logs them too. */
    public static class ErrorRecorder implements RequestExecutionInterceptor {
        public final AtomicLong errorCount = new AtomicLong();
        public final Set<Throwable> errors = Collections.newSetFromMap(
                new ConcurrentHashMap<Throwable, Boolean>());

        @Override
        public boolean handleException(IdSession session, RequestContext context, Throwable throwable) {
            errorCount.incrementAndGet();
            errors.add(throwable);
            return false;
        }
    }

    /** Concrete dispatcher with no-op session lifecycle callbacks and session event counters. */
    public static class TestDispatcher extends ChainedMessageDispatcher {
        public final AtomicLong sessionCreatedCount = new AtomicLong();
        public final AtomicLong sessionClosedCount = new AtomicLong();

        @Override
        public void onSessionCreated(IdSession session) {
            sessionCreatedCount.incrementAndGet();
        }

        @Override
        public void onSessionClosed(IdSession session) {
            sessionClosedCount.incrementAndGet();
        }
    }

    /**
     * Builds the production-shaped chain: real preprocessing filter followed by
     * a filter that delegates to the supplied scheduler (inline processor in
     * embedded tests, thread-pool/real scheduler in loopback tests).
     */
    public static TestDispatcher buildDispatcher(MessageFactory messageFactory,
                                                  MessageHandlerRegister register,
                                                  final RequestScheduler scheduler) {
        TestDispatcher dispatcher = new TestDispatcher();
        dispatcher.addIoFilter(new PreprocessingIoMessageFilter(messageFactory, register));
        dispatcher.addIoFilter(new jforgame.socket.core.dispatch.IoMessageFilter() {
            @Override
            public boolean filter(IdSession session, RequestContext context) {
                scheduler.schedule(session, context);
                return true;
            }
        });
        return dispatcher;
    }
}
