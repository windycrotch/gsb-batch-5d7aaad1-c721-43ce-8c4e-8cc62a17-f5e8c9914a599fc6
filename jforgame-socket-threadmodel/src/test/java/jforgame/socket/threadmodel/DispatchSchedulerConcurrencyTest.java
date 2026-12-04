package jforgame.socket.threadmodel;

import jforgame.socket.core.dispatch.PreprocessingIoMessageFilter;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.dispatch.RequestCompletionListener;
import jforgame.socket.core.execution.RequestExecutionInterceptor;
import jforgame.socket.core.protocol.message.DefaultMessageHeader;
import jforgame.socket.core.protocol.annotation.MessageMeta;
import jforgame.socket.core.protocol.message.SocketDataFrame;
import jforgame.socket.core.registry.CommonMessageHandlerRegister;
import jforgame.socket.core.protocol.message.DefaultMessageFactory;
import jforgame.socket.core.session.IdSession;
import jforgame.socket.core.support.SessionResponseSender;
import jforgame.threadmodel.dispatch.DispatchThreadModel;
import org.junit.After;
import org.junit.Test;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

/**
 * Concurrency acceptance test for the production wiring
 * {@link RequestSchedulers#newDispatchScheduler(DispatchThreadModel,
 * jforgame.socket.threadmodel.dispatch.RequestDispatchKeyResolver,
 * jforgame.socket.core.execution.RequestResponseSender, RequestExecutionInterceptor...)}
 * with the real sharded {@link DispatchThreadModel} business threads.
 * <p>
 * Multiple sessions concurrently send requests to one shared controller; the
 * dispatch key is the session id, so requests of one session are serialized on
 * one worker while different sessions spread across workers. The test drives
 * all four terminal branches cyclically and asserts:
 * </p>
 * <ul>
 *     <li>the completion/cleanup total equals the request count exactly once;</li>
 *     <li>outcome distribution and error/reject counters are exact;</li>
 *     <li>only normal requests produce responses, with no cross-session mixing;</li>
 *     <li>no session is closed and no per-request session lease leaks;</li>
 *     <li>more than one dispatch worker actually executed tasks.</li>
 * </ul>
 */
public class DispatchSchedulerConcurrencyTest {

    private static final int SESSION_COUNT = 6;
    private static final int WORKER_COUNT = 4;
    private static final int REQUEST_COUNT = 300;
    private static final String[] MODES = {"normal", "empty", "reject", "boom"};

    private DispatchThreadModel threadModel;

    @After
    public void tearDown() {
        if (threadModel != null) {
            threadModel.shutDown();
        }
    }

    @Test(timeout = 180_000)
    public void realDispatchThreads_concurrentSessions_allRequestsFinalizeExactlyOnce() throws Exception {
        DefaultMessageFactory factory = new DefaultMessageFactory();
        factory.registerMessage(ThreadReq.CMD, ThreadReq.class);
        factory.registerMessage(ThreadRes.CMD, ThreadRes.class);

        ThreadController controller = new ThreadController();
        CommonMessageHandlerRegister register =
                new CommonMessageHandlerRegister(Collections.singletonList(controller), factory);
        PreprocessingIoMessageFilter preprocess = new PreprocessingIoMessageFilter(factory, register);

        LeaseCleanup cleanup = new LeaseCleanup();
        ModeReject reject = new ModeReject();
        ErrorRecorder errors = new ErrorRecorder();

        threadModel = new DispatchThreadModel(WORKER_COUNT);

        CountDownLatch allDone = new CountDownLatch(REQUEST_COUNT);
        RecordingListener listener = new RecordingListener(allDone);

        jforgame.socket.core.dispatch.RequestScheduler scheduler =
                RequestSchedulers.newDispatchScheduler(
                        threadModel,
                        context -> ((MemSession) context.getSession()).getKey(),
                        SessionResponseSender.INSTANCE,
                        cleanup, reject, errors);

        List<MemSession> sessions = new ArrayList<MemSession>();
        for (int i = 0; i < SESSION_COUNT; i++) {
            sessions.add(new MemSession(i));
        }

        for (int seq = 0; seq < REQUEST_COUNT; seq++) {
            String mode = MODES[seq % MODES.length];
            MemSession session = sessions.get(seq % SESSION_COUNT);

            ThreadReq request = new ThreadReq(seq, mode);
            RequestContext context = new RequestContext();
            context.setSession(session);
            context.setRequest(request);
            DefaultMessageHeader header = new DefaultMessageHeader();
            header.setCmd(ThreadReq.CMD);
            header.setIndex(seq);
            header.setMsgLength(DefaultMessageHeader.SIZE);
            context.setHeader(header);
            context.addCompletionListener(listener);

            // IO-thread style preprocessing (routing + parameter binding).
            assertTrue(preprocess.filter(session, context));
            // Enqueue to the sharded business thread model.
            scheduler.schedule(session, context);
        }

        assertTrue("all requests must finalize within the timeout", allDone.await(90, TimeUnit.SECONDS));

        int perMode = REQUEST_COUNT / MODES.length;

        assertEquals(REQUEST_COUNT, listener.count.get());
        assertEquals(REQUEST_COUNT, listener.contexts.size());
        assertEquals(REQUEST_COUNT, cleanup.afterCount.get());
        assertEquals(REQUEST_COUNT, cleanup.cleanedContexts.size());
        assertEquals(perMode, reject.rejectCount.get());
        assertEquals(perMode, errors.errorCount.get());
        assertEquals(REQUEST_COUNT - perMode, controller.invokeCount.get());

        assertEquals((long) perMode, listener.outcomeCount(RequestOutcome.RESPONSE_SENT));
        assertEquals((long) perMode, listener.outcomeCount(RequestOutcome.NO_RESPONSE));
        assertEquals((long) perMode, listener.outcomeCount(RequestOutcome.REJECTED));
        assertEquals((long) perMode, listener.outcomeCount(RequestOutcome.EXECUTION_FAILED));

        int totalSent = 0;
        for (MemSession session : sessions) {
            totalSent += session.sent.size();
            assertEquals(0, session.closeCount.get());
            assertFalse("lease leaked on session " + session.key,
                    session.attrs.keySet().stream().anyMatch(k -> k.startsWith("TEMP_LEASE_")));
            // Every recorded response belongs to a normal request index.
            for (Object packet : session.sent) {
                SocketDataFrame frame = (SocketDataFrame) packet;
                assertTrue(frame.getMessage() instanceof ThreadRes);
                ThreadRes res = (ThreadRes) frame.getMessage();
                assertTrue(res.getEcho().contains("seq=" + frame.getIndex()));
            }
        }
        assertEquals("only normal requests produce responses", perMode, totalSent);

        assertTrue("tasks must run on multiple dispatch workers, actual threads=" + cleanup.workerThreads,
                cleanup.workerThreads.size() >= 2);
    }

    @MessageMeta(cmd = ThreadReq.CMD)
    public static final class ThreadReq {
        public static final int CMD = 5001;
        private int seq;
        private String mode;

        public ThreadReq() {
        }

        public ThreadReq(int seq, String mode) {
            this.seq = seq;
            this.mode = mode;
        }

        public int getSeq() {
            return seq;
        }

        public void setSeq(int seq) {
            this.seq = seq;
        }

        public String getMode() {
            return mode;
        }

        public void setMode(String mode) {
            this.mode = mode;
        }
    }

    @MessageMeta(cmd = ThreadRes.CMD)
    public static final class ThreadRes {
        public static final int CMD = 5002;
        private String echo;

        public ThreadRes() {
        }

        public ThreadRes(String echo) {
            this.echo = echo;
        }

        public String getEcho() {
            return echo;
        }

        public void setEcho(String echo) {
            this.echo = echo;
        }
    }

    public static final class ThreadController {
        final AtomicLong invokeCount = new AtomicLong();

        @jforgame.socket.core.protocol.annotation.RequestHandler
        public ThreadRes handle(IdSession session, int index, ThreadReq request) {
            invokeCount.incrementAndGet();
            String mode = request.getMode();
            if ("boom".equals(mode)) {
                throw new IllegalStateException("thread-model boom seq=" + request.getSeq());
            }
            if ("empty".equals(mode)) {
                return null;
            }
            return new ThreadRes("echo:seq=" + request.getSeq() + ",index=" + index);
        }
    }

    public static final class LeaseCleanup implements RequestExecutionInterceptor {
        final AtomicLong afterCount = new AtomicLong();
        final Set<RequestContext> cleanedContexts = Collections.newSetFromMap(new ConcurrentHashMap<RequestContext, Boolean>());
        final Set<String> workerThreads = Collections.newSetFromMap(new ConcurrentHashMap<String, Boolean>());
        private final AtomicLong leaseSeq = new AtomicLong();

        @Override
        public boolean beforeExecute(IdSession session, RequestContext context) {
            long id = leaseSeq.incrementAndGet();
            String key = "TEMP_LEASE_" + id;
            context.setAttribute("leaseKey", key);
            session.setAttribute(key, id);
            return true;
        }

        @Override
        public void afterExecute(IdSession session, RequestContext context) {
            afterCount.incrementAndGet();
            cleanedContexts.add(context);
            workerThreads.add(Thread.currentThread().getName());
            Object key = context.getAttribute("leaseKey");
            if (key != null) {
                session.removeAttribute((String) key);
            }
        }
    }

    public static final class ModeReject implements RequestExecutionInterceptor {
        final AtomicLong rejectCount = new AtomicLong();

        @Override
        public boolean beforeExecute(IdSession session, RequestContext context) {
            Object request = context.getRequest();
            if (request instanceof ThreadReq && "reject".equals(((ThreadReq) request).getMode())) {
                rejectCount.incrementAndGet();
                return false;
            }
            return true;
        }
    }

    public static final class ErrorRecorder implements RequestExecutionInterceptor {
        final AtomicLong errorCount = new AtomicLong();

        @Override
        public boolean handleException(IdSession session, RequestContext context, Throwable throwable) {
            errorCount.incrementAndGet();
            return false;
        }
    }

    public static final class RecordingListener implements RequestCompletionListener {
        final AtomicLong count = new AtomicLong();
        final Set<RequestContext> contexts = Collections.newSetFromMap(new ConcurrentHashMap<RequestContext, Boolean>());
        final Map<RequestOutcome, AtomicLong> outcomes = new ConcurrentHashMap<RequestOutcome, AtomicLong>();
        private final CountDownLatch latch;

        RecordingListener(CountDownLatch latch) {
            this.latch = latch;
            for (RequestOutcome outcome : RequestOutcome.values()) {
                outcomes.put(outcome, new AtomicLong());
            }
        }

        long outcomeCount(RequestOutcome outcome) {
            return outcomes.get(outcome).get();
        }

        @Override
        public void onCompleted(IdSession session, RequestContext context, RequestOutcome outcome) {
            count.incrementAndGet();
            contexts.add(context);
            outcomes.get(outcome).incrementAndGet();
            latch.countDown();
        }
    }

    public static final class MemSession implements IdSession {
        final long key;
        final Map<String, Object> attrs = new ConcurrentHashMap<String, Object>();
        final List<Object> sent = Collections.synchronizedList(new ArrayList<Object>());
        final AtomicLong closeCount = new AtomicLong();

        MemSession(long key) {
            this.key = key;
        }

        public long getKey() {
            return key;
        }

        @Override
        public String getId() {
            return "mem-" + key;
        }

        @Override
        public String getOwnerId() {
            return null;
        }

        @Override
        public void setOwnerId(String ownerId) {
        }

        @Override
        public void send(Object packet) {
            sent.add(packet);
        }

        @Override
        public void sendAndClose(Object packet) throws IOException {
            send(packet);
            close();
        }

        @Override
        public InetSocketAddress getRemoteAddress() {
            return new InetSocketAddress("127.0.0.1", 1);
        }

        @Override
        public String getRemoteIP() {
            return "127.0.0.1";
        }

        @Override
        public int getRemotePort() {
            return 1;
        }

        @Override
        public InetSocketAddress getLocalAddress() {
            return new InetSocketAddress("127.0.0.1", 2);
        }

        @Override
        public String getLocalIP() {
            return "127.0.0.1";
        }

        @Override
        public int getLocalPort() {
            return 2;
        }

        @Override
        public void setAttribute(String key, Object value) {
            attrs.put(key, value);
        }

        @Override
        public Object getAttribute(String key) {
            return attrs.get(key);
        }

        @Override
        public void removeAttribute(String key) {
            attrs.remove(key);
        }

        @Override
        public Object getRawSession() {
            return this;
        }

        @Override
        public void close() throws IOException {
            closeCount.incrementAndGet();
        }
    }
}
