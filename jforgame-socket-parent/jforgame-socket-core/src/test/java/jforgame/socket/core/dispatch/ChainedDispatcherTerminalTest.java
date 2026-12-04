package jforgame.socket.core.dispatch;

import jforgame.socket.core.fixture.ChainTestHarness;
import jforgame.socket.core.fixture.FakeSession;
import jforgame.socket.core.fixture.LogCapture;
import jforgame.socket.core.fixture.RecordingCompletionListener;
import org.junit.Test;

import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertTrue;

/**
 * Tests the IO-thread dispatch chain terminal contract:
 * <ul>
 *     <li>a filter throwing terminates only this request (DISPATCH_FAILED),
 *     is logged with the cause, stops later filters and notifies completion once;</li>
 *     <li>a filter returning false terminates the request as DISPATCH_REJECTED;</li>
 *     <li>the same dispatcher/session keeps processing later requests and is never closed;</li>
 *     <li>the real preprocessing + scheduling chain drives all business branches
 *     (the four-branch behaviour itself is covered by RequestProcessorLifecycleTest).</li>
 * </ul>
 */
public class ChainedDispatcherTerminalTest {

    /** Marker request type that makes the throwing filter fail. */
    private static final class BoomMarker {
    }

    @Test
    public void filterThrowing_terminatesRequest_logsError_skipsLaterFilters_notifiesOnce() {
        FakeSession session = new FakeSession();
        RequestContext context = new RequestContext();
        RecordingCompletionListener completion = new RecordingCompletionListener();
        context.addCompletionListener(completion);

        AtomicBoolean laterFilterRan = new AtomicBoolean(false);

        ChainedMessageDispatcher dispatcher = new jforgame.socket.core.fixture.TestChainDispatcher();
        dispatcher.addIoFilter((s, c) -> {
            throw new RuntimeException("filter boom");
        });
        dispatcher.addIoFilter((s, c) -> {
            laterFilterRan.set(true);
            return true;
        });

        try (LogCapture logs = new LogCapture()) {
            // Must not propagate: ChannelIoHandler relies on dispatch() not throwing.
            dispatcher.dispatch(session, context);

            assertEquals(RequestOutcome.DISPATCH_FAILED, context.getOutcome());
            assertNotNull(context.getError());
            assertTrue(context.getError().getMessage().contains("filter boom"));
            assertEquals(1, completion.getCount());
            assertEquals(RequestOutcome.DISPATCH_FAILED, completion.getOutcomes().get(0));
            assertFalse("filters after the throwing one must not execute", laterFilterRan.get());
            assertEquals(0, session.getCloseCount());
            assertTrue("chain filter failure must be logged",
                    logs.hasErrorContaining("io message filter"));
        }
    }

    @Test
    public void filterReturningFalse_terminatesAsRejected_skipsLaterFilters() {
        FakeSession session = new FakeSession();
        RequestContext context = new RequestContext();
        RecordingCompletionListener completion = new RecordingCompletionListener();
        context.addCompletionListener(completion);

        AtomicBoolean laterFilterRan = new AtomicBoolean(false);

        ChainedMessageDispatcher dispatcher = new jforgame.socket.core.fixture.TestChainDispatcher();
        dispatcher.addIoFilter((s, c) -> false);
        dispatcher.addIoFilter((s, c) -> {
            laterFilterRan.set(true);
            return true;
        });

        dispatcher.dispatch(session, context);

        assertEquals(RequestOutcome.DISPATCH_REJECTED, context.getOutcome());
        assertEquals(1, completion.getCount());
        assertFalse(laterFilterRan.get());
        assertEquals(0, session.getCloseCount());
    }

    @Test
    public void afterFilterFailure_sameDispatcherAndSession_stillProcessesNextRequest() {
        FakeSession session = new FakeSession();
        AtomicInteger passFilterCalls = new AtomicInteger();

        ChainedMessageDispatcher dispatcher = new jforgame.socket.core.fixture.TestChainDispatcher();
        // First filter fails only for the boom marker, passes everything else.
        dispatcher.addIoFilter((s, c) -> {
            if (c.getRequest() instanceof BoomMarker) {
                throw new IllegalStateException("marker filter failure");
            }
            return true;
        });
        dispatcher.addIoFilter((s, c) -> {
            passFilterCalls.incrementAndGet();
            return true;
        });

        // 1) Failing request -> terminal failure, second filter skipped.
        RequestContext bad = new RequestContext();
        bad.setSession(session);
        bad.setRequest(new BoomMarker());
        RecordingCompletionListener badCompletion = new RecordingCompletionListener();
        bad.addCompletionListener(badCompletion);
        dispatcher.dispatch(session, bad);
        assertEquals(RequestOutcome.DISPATCH_FAILED, bad.getOutcome());
        assertEquals(1, badCompletion.getCount());
        assertEquals(0, passFilterCalls.get());
        assertEquals(0, session.getCloseCount());

        // 2) A normal request on the SAME session/dispatcher traverses the whole chain.
        RequestContext good = new RequestContext();
        good.setSession(session);
        good.setRequest(new Object());
        dispatcher.dispatch(session, good);
        assertEquals(1, passFilterCalls.get());
        assertFalse("a fully passed chain does not finalize the context itself; "
                + "the downstream processor owns the terminal state", good.isFinalized());
        assertEquals(0, session.getCloseCount());
        assertFalse(session.isClosed());

        // 3) Another failing request still terminates cleanly (no state leak between requests).
        RequestContext bad2 = new RequestContext();
        bad2.setSession(session);
        bad2.setRequest(new BoomMarker());
        RecordingCompletionListener bad2Completion = new RecordingCompletionListener();
        bad2.addCompletionListener(bad2Completion);
        dispatcher.dispatch(session, bad2);
        assertEquals(RequestOutcome.DISPATCH_FAILED, bad2.getOutcome());
        assertEquals(1, bad2Completion.getCount());
        assertEquals(1, passFilterCalls.get());
    }

    @Test
    public void fullChainWithPreprocessing_drivesExceptionBranch_andRecovers() {
        // Integration through the real PreprocessingIoMessageFilter and the
        // processor-backed scheduling filter (same wiring shape as production).
        ChainTestHarness harness = new ChainTestHarness();
        FakeSession session = new FakeSession();

        ChainTestHarness.Result boom = harness.dispatchSample(session, 1, "boom", 1);
        assertEquals(RequestOutcome.EXECUTION_FAILED, boom.context.getOutcome());
        assertEquals(1, harness.cleanupInterceptor.getAfterCount());
        assertEquals(0, session.getCloseCount());

        ChainTestHarness.Result ok = harness.dispatchSample(session, 2, "normal", 2);
        assertEquals(RequestOutcome.RESPONSE_SENT, ok.context.getOutcome());
        assertEquals(1, session.getSentCount());
        assertEquals(2, harness.cleanupInterceptor.getAfterCount());
        assertEquals(0, session.getCloseCount());
    }
}
