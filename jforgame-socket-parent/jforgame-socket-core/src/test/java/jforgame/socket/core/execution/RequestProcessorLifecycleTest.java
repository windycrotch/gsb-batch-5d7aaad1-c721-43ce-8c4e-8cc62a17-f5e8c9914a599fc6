package jforgame.socket.core.execution;

import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.fixture.ChainTestHarness;
import jforgame.socket.core.fixture.FakeSession;
import jforgame.socket.core.fixture.LeaseCleanupInterceptor;
import jforgame.socket.core.fixture.LogCapture;
import jforgame.socket.core.fixture.RecordingCompletionListener;
import jforgame.socket.core.fixture.SampleController;
import jforgame.socket.core.fixture.SampleResponse;
import jforgame.socket.core.protocol.message.DefaultMessageHeader;
import jforgame.socket.core.registry.MessageExecutor;
import jforgame.socket.core.registry.MessageHandlerMethod;
import jforgame.socket.core.session.IdSession;
import jforgame.socket.core.support.SessionResponseSender;
import org.junit.Test;

import java.lang.reflect.Method;
import java.util.concurrent.atomic.AtomicLong;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

/**
 * Covers the four deterministic terminal states of a request entering business
 * processing through the real chain (preprocessing -> scheduler -> processor ->
 * controller -> response sender):
 * <ol>
 *     <li>controller returns a non-null response ({@link RequestOutcome#RESPONSE_SENT});</li>
 *     <li>controller returns null / is void ({@link RequestOutcome#NO_RESPONSE});</li>
 *     <li>rejected by a before-execution interceptor ({@link RequestOutcome#REJECTED});</li>
 *     <li>controller throws ({@link RequestOutcome#EXECUTION_FAILED}).</li>
 * </ol>
 * For every branch the test asserts exactly-once cleanup, exactly-once completion
 * notification, correct response content/index, no session close, and (for the
 * failure branch) observable + logged exception followed by successful handling
 * of the next request on the same session.
 */
public class RequestProcessorLifecycleTest {

    private boolean hasLeaseLeft(FakeSession session) {
        return session.getAttributeKeys().stream().anyMatch(k -> k.startsWith("TEMP_LEASE_"));
    }

    @Test
    public void normalResponse_hasTerminalState_runsCleanupOnce_andKeepsResponseContract() {
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        ChainTestHarness.Result result = harness.dispatchSample(session, 1, "normal", 7);

        RequestContext ctx = result.context;
        assertEquals(RequestOutcome.RESPONSE_SENT, ctx.getOutcome());
        assertNull(ctx.getError());

        // Response content and message type are unchanged.
        assertEquals(1, session.getSentCount());
        FakeSession.SentPacket packet = session.getSentPackets().get(0);
        assertEquals(7, packet.getIndex());
        assertTrue("response must be the registered SampleResponse", packet.getMessage() instanceof SampleResponse);
        assertEquals("echo:mode=normal,index=7,seq=1", ((SampleResponse) packet.getMessage()).getEcho());

        // Cleanup ran exactly once and released the session-bound lease.
        assertEquals(1, harness.cleanupInterceptor.getBeforeCount());
        assertEquals(1, harness.cleanupInterceptor.getAfterCount());
        assertEquals(1, harness.cleanupInterceptor.getCleanedContexts().size());
        assertEquals(Boolean.TRUE, ctx.getAttribute(LeaseCleanupInterceptor.CLEANED_ATTR));
        assertFalse("temporary lease must be released after completion", hasLeaseLeft(session));

        // Completion listeners fire exactly once.
        assertEquals(1, result.completion.getCount());
        assertEquals(1, result.completion.getCompletedContexts().size());
        assertEquals(RequestOutcome.RESPONSE_SENT, result.completion.getOutcomes().get(0));

        // Controller invoked once; session never closed.
        assertEquals(1, harness.controller.getInvokeCount());
        assertEquals(0, session.getCloseCount());
        assertFalse(session.isClosed());
    }

    @Test
    public void nullReturn_reachesNoResponseTerminal_runsCleanupOnce_andSendsNothing() {
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        ChainTestHarness.Result result = harness.dispatchSample(session, 2, "empty", 8);

        assertEquals(RequestOutcome.NO_RESPONSE, result.context.getOutcome());
        assertNull(result.context.getError());
        assertEquals(0, session.getSentCount());
        assertEquals(1, harness.controller.getInvokeCount());
        assertEquals(1, harness.cleanupInterceptor.getAfterCount());
        assertEquals(1, result.completion.getCount());
        assertFalse(hasLeaseLeft(session));
        assertEquals(0, session.getCloseCount());
    }

    @Test
    public void voidControllerMethod_reachesNoResponseTerminal() {
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        ChainTestHarness.Result result = harness.dispatchVoid(session, 3, 9);

        assertEquals(RequestOutcome.NO_RESPONSE, result.context.getOutcome());
        assertEquals(0, session.getSentCount());
        assertEquals(1, harness.controller.getInvokeCount());
        assertEquals(1, harness.cleanupInterceptor.getAfterCount());
        assertEquals(1, result.completion.getCount());
        assertFalse(hasLeaseLeft(session));
    }

    @Test
    public void rejectedByBeforeInterceptor_reachesRejectedTerminal_runsCleanupOnce_andSkipsController() {
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        ChainTestHarness.Result result = harness.dispatchSample(session, 4, "reject", 10);

        RequestContext ctx = result.context;
        assertEquals(RequestOutcome.REJECTED, ctx.getOutcome());
        assertNull("rejection is not an error", ctx.getError());

        assertEquals(1, harness.rejectInterceptor.getRejectCount());
        assertEquals("controller must not run when rejected", 0L, harness.controller.getInvokeCount());
        assertEquals("rejected request must not produce a response", 0, session.getSentCount());

        // The request-level cleanup still runs exactly once even though the
        // before-chain was stopped by the rejecting interceptor.
        assertEquals(1, harness.cleanupInterceptor.getBeforeCount());
        assertEquals(1, harness.cleanupInterceptor.getAfterCount());
        assertEquals(Boolean.TRUE, ctx.getAttribute(LeaseCleanupInterceptor.CLEANED_ATTR));
        assertFalse("lease attached by the cleanup interceptor must still be released", hasLeaseLeft(session));

        assertEquals(1, result.completion.getCount());
        assertEquals(RequestOutcome.REJECTED, result.completion.getOutcomes().get(0));
        assertEquals(0, session.getCloseCount());
    }

    @Test
    public void controllerThrows_reachesFailedTerminal_cleanupRuns_errorObservedAndLogged_sessionRecovers() {
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        try (LogCapture logs = new LogCapture()) {
            ChainTestHarness.Result failed = harness.dispatchSample(session, 5, "boom", 11);

            RequestContext ctx = failed.context;
            assertEquals(RequestOutcome.EXECUTION_FAILED, ctx.getOutcome());
            assertNotNull("exception must be stored on the context", ctx.getError());
            assertTrue("original controller exception must be preserved in the cause chain",
                    containsMessage(ctx.getError(), SampleController.BOOM_MESSAGE));

            // Upper-layer observation: the exception interceptor saw it.
            assertEquals(1, harness.errorInterceptor.getHandleCount());
            assertEquals(1, harness.errorInterceptor.getErrors().size());
            assertTrue(containsMessage(harness.errorInterceptor.getErrors().get(0), SampleController.BOOM_MESSAGE));

            // Logged by the framework default handler (the recording interceptor
            // returns false = unhandled), with the throwable attached.
            assertTrue("failure must be logged at ERROR level", logs.hasErrorContaining("request execution failed"));
            assertTrue("logged error must carry the controller exception type",
                    logs.hasErrorWithThrowable(IllegalStateException.class));

            // Cleanup still runs exactly once and releases session temp state.
            assertEquals(1, harness.cleanupInterceptor.getAfterCount());
            assertEquals(Boolean.TRUE, ctx.getAttribute(LeaseCleanupInterceptor.CLEANED_ATTR));
            assertFalse(hasLeaseLeft(session));

            // No fake outbound response for the failed request; session NOT closed.
            assertEquals(0, session.getSentCount());
            assertEquals(0, session.getCloseCount());
            assertFalse(session.isClosed());
            assertEquals(1, failed.completion.getCount());
            assertEquals(RequestOutcome.EXECUTION_FAILED, failed.completion.getOutcomes().get(0));

            // The same session keeps serving subsequent requests normally.
            ChainTestHarness.Result recovered = harness.dispatchSample(session, 6, "normal", 12);
            assertEquals(RequestOutcome.RESPONSE_SENT, recovered.context.getOutcome());
            assertEquals(1, session.getSentCount());
            FakeSession.SentPacket packet = session.getSentPackets().get(0);
            assertEquals(12, packet.getIndex());
            assertEquals("echo:mode=normal,index=12,seq=6",
                    ((SampleResponse) packet.getMessage()).getEcho());

            // Both requests finalized exactly once; totals match request count.
            assertEquals(2, harness.controller.getInvokeCount());
            assertEquals(2, harness.cleanupInterceptor.getAfterCount());
            assertEquals(2, harness.cleanupInterceptor.getCleanedContexts().size());
            assertEquals(0, session.getCloseCount());
            assertFalse(session.isClosed());
            assertFalse(hasLeaseLeft(session));
        }
    }

    @Test
    public void cleanupCallbackThrowing_isIsolated_remainingCallbacksAndCompletionStillRun() throws Exception {
        SampleController controller = new SampleController();
        FakeSession session = new FakeSession();

        // First finalization callback always throws.
        RequestExecutionInterceptor throwingCleanup = new RequestExecutionInterceptor() {
            @Override
            public void afterExecute(IdSession session, RequestContext context) {
                throw new RuntimeException("cleanup failure");
            }
        };
        final AtomicLong goodAfterCalls = new AtomicLong();
        RequestExecutionInterceptor trackingCleanup = new RequestExecutionInterceptor() {
            @Override
            public void afterExecute(IdSession session, RequestContext context) {
                goodAfterCalls.incrementAndGet();
            }
        };

        RecordingCompletionListener completion = new RecordingCompletionListener();
        RequestProcessor processor = new RequestProcessor(SessionResponseSender.INSTANCE,
                throwingCleanup, trackingCleanup);

        RequestContext ctx = buildEchoContext(controller, session, new jforgame.socket.core.fixture.SampleRequest(9, "normal"), 99);
        ctx.addCompletionListener(completion);

        try (LogCapture logs = new LogCapture()) {
            processor.process(session, ctx);

            assertEquals(RequestOutcome.RESPONSE_SENT, ctx.getOutcome());
            assertEquals("response was already sent before cleanup", 1, session.getSentCount());
            assertEquals("later cleanup interceptor must still run", 1L, goodAfterCalls.get());
            assertEquals("completion listeners must still fire", 1L, completion.getCount());
            assertTrue("cleanup exception must be logged", logs.hasErrorContaining("afterExecute finalization failed"));
        }
    }

    /** Builds a bound context for {@link SampleController#echo} without the IO chain. */
    static RequestContext buildEchoContext(SampleController controller, FakeSession session,
                                           jforgame.socket.core.fixture.SampleRequest request, int index) throws Exception {
        Method method = SampleController.class.getMethod("echo",
                jforgame.socket.core.session.IdSession.class, int.class,
                jforgame.socket.core.fixture.SampleRequest.class);
        MessageExecutor executor = MessageHandlerMethod.valueOf(method, method.getParameterTypes(), controller);

        DefaultMessageHeader header = new DefaultMessageHeader();
        header.setCmd(jforgame.socket.core.fixture.SampleMessages.REQ_CMD);
        header.setIndex(index);

        RequestContext ctx = new RequestContext();
        ctx.setSession(session);
        ctx.setRequest(request);
        ctx.setHeader(header);
        ctx.setMethodExecutor(executor);
        ctx.setParams(new Object[]{session, index, request});
        return ctx;
    }

    private static boolean containsMessage(Throwable throwable, String fragment) {
        Throwable cur = throwable;
        int guard = 0;
        while (cur != null && guard++ < 16) {
            String msg = cur.getMessage();
            if (msg != null && msg.contains(fragment)) {
                return true;
            }
            cur = cur.getCause();
        }
        return false;
    }
}
