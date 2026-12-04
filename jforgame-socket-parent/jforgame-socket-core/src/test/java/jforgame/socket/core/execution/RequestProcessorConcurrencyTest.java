package jforgame.socket.core.execution;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.fixture.FakeSession;
import jforgame.socket.core.fixture.LeaseCleanupInterceptor;
import jforgame.socket.core.fixture.ModeRejectInterceptor;
import jforgame.socket.core.fixture.RecordingCompletionListener;
import jforgame.socket.core.fixture.RecordingExceptionInterceptor;
import jforgame.socket.core.fixture.SampleController;
import jforgame.socket.core.fixture.SampleRequest;
import jforgame.socket.core.fixture.SampleResponse;
import org.junit.Test;

import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertTrue;

/**
 * Concurrency coverage for many sessions issuing requests to the SAME shared
 * controller/processor/interceptors on multiple business threads.
 * <p>
 * Verifies the invariants from the acceptance criteria:
 * <ul>
 *     <li>total finalization/cleanup count equals the request count, exactly once each;</li>
 *     <li>per-request outcomes and recorded contexts do not cross-contaminate;</li>
 *     <li>statistics of sends (recorded by fake sessions) have no loss/duplication;</li>
 *     <li>no session is closed and no session-bound temporary lease leaks.</li>
 * </ul>
 * The four modes are cycled evenly so every terminal branch runs concurrently.
 */
public class RequestProcessorConcurrencyTest {

    private static final int SESSION_COUNT = 8;
    private static final int THREAD_COUNT = 16;
    private static final int REQUEST_COUNT = 240;
    private static final String[] MODES = {"normal", "empty", "reject", "boom"};

    @Test(timeout = 120_000)
    public void concurrentRequestsAcrossSessions_finalizeExactlyOnce_withoutCrossContamination() throws Exception {
        SampleController controller = new SampleController();
        LeaseCleanupInterceptor cleanup = new LeaseCleanupInterceptor();
        ModeRejectInterceptor rejectInterceptor = new ModeRejectInterceptor();
        RecordingExceptionInterceptor errorInterceptor = new RecordingExceptionInterceptor();

        CountDownLatch completedLatch = new CountDownLatch(REQUEST_COUNT);
        RecordingCompletionListener completion = new RecordingCompletionListener(completedLatch);

        RequestProcessor processor = new RequestProcessor(
                (session, context) -> {
                    // Use the real default sender semantics against FakeSession.
                    session.send(context.getHeader().getIndex(), context.getResponse());
                },
                cleanup, rejectInterceptor, errorInterceptor);

        List<FakeSession> sessions = new ArrayList<FakeSession>();
        for (int i = 0; i < SESSION_COUNT; i++) {
            sessions.add(new FakeSession(i));
        }

        ExecutorService pool = Executors.newFixedThreadPool(THREAD_COUNT);
        List<Future<?>> futures = new ArrayList<Future<?>>();
        try {
            for (int seq = 0; seq < REQUEST_COUNT; seq++) {
                final int requestSeq = seq;
                final String mode = MODES[seq % MODES.length];
                final FakeSession session = sessions.get(seq % SESSION_COUNT);

                final RequestContext context = RequestProcessorLifecycleTest.buildEchoContext(
                        controller, session, new SampleRequest(requestSeq, mode), requestSeq);
                context.addCompletionListener(completion);

                futures.add(pool.submit(new Runnable() {
                    @Override
                    public void run() {
                        processor.process(session, context);
                    }
                }));
            }

            for (Future<?> future : futures) {
                future.get(60, TimeUnit.SECONDS);
            }
            assertTrue("all requests must reach terminal completion within timeout",
                    completedLatch.await(60, TimeUnit.SECONDS));
        } finally {
            pool.shutdown();
            assertTrue(pool.awaitTermination(30, TimeUnit.SECONDS));
        }

        int perMode = REQUEST_COUNT / MODES.length;

        // 1) Every request finalized exactly once (listener + cleanup interceptor).
        assertEquals("completion notifications must equal request count",
                REQUEST_COUNT, completion.getCount());
        assertEquals("each context must be notified exactly once",
                REQUEST_COUNT, completion.getCompletedContexts().size());
        assertEquals("cleanup afterExecute must run once per request",
                REQUEST_COUNT, cleanup.getAfterCount());
        assertEquals("cleanup beforeExecute must run once per request",
                REQUEST_COUNT, cleanup.getBeforeCount());
        assertEquals(REQUEST_COUNT, cleanup.getCleanedContexts().size());

        // 2) Outcome distribution is exact and uncontaminated.
        assertEquals(perMode, completion.countOutcome(RequestOutcome.RESPONSE_SENT));
        assertEquals(perMode, completion.countOutcome(RequestOutcome.NO_RESPONSE));
        assertEquals(perMode, completion.countOutcome(RequestOutcome.REJECTED));
        assertEquals(perMode, completion.countOutcome(RequestOutcome.EXECUTION_FAILED));

        // 3) Branch counters of the supporting interceptors.
        assertEquals(perMode, rejectInterceptor.getRejectCount());
        assertEquals(perMode, errorInterceptor.getHandleCount());
        assertEquals("controller runs for normal/empty/boom but not rejected",
                perMode * 3L, controller.getInvokeCount());

        // 4) Outbound records: exactly the normal requests produce one response each.
        AtomicInteger totalSent = new AtomicInteger();
        for (FakeSession session : sessions) {
            totalSent.addAndGet(session.getSentCount());
            assertEquals("no session must be closed due to request failures", 0, session.getCloseCount());
            assertFalse("no temporary lease may leak on session " + session.getSessionKey(),
                    session.getAttributeKeys().stream().anyMatch(k -> k.startsWith("TEMP_LEASE_")));
        }
        assertEquals("only normal requests yield outbound responses", perMode, totalSent.get());

        // Every sent packet is the expected response with the request's index/seq,
        // proving responses are not mixed between concurrent requests.
        List<Integer> seenIndexes = new ArrayList<Integer>();
        for (FakeSession session : sessions) {
            for (FakeSession.SentPacket packet : session.getSentPackets()) {
                assertTrue(packet.getMessage() instanceof SampleResponse);
                seenIndexes.add(packet.getIndex());
                SampleResponse response = (SampleResponse) packet.getMessage();
                assertTrue("response content must carry its own seq",
                        response.getEcho().contains("seq=" + packet.getIndex()));
                assertTrue(response.getEcho().contains("mode=normal"));
            }
        }
        assertEquals("one distinct response index per normal request", perMode,
                new java.util.HashSet<Integer>(seenIndexes).size());
    }
}
