package jforgame.socket.core.monitoring;

import org.junit.Test;

import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

/**
 * Concurrency and exactness tests for {@link TrafficStatistic}.
 * The counters are updated from many threads (as decoder/encoder IO threads and
 * business send paths can overlap); totals must never lose or duplicate updates.
 */
public class TrafficStatisticConcurrencyTest {

    private static final int REQ_CMD = 77001;
    private static final int RES_CMD = 77002;
    private static final int BYTES_PER_FRAME = 64;
    private static final int THREADS = 16;
    private static final int PER_THREAD = 2000;

    @Test(timeout = 120_000)
    public void concurrentAccounting_totalsAreExact_noLossOrDuplication() throws Exception {
        TrafficStatistic.resetReceivedBytes();
        TrafficStatistic.resetSentBytes();

        final int totalUpdates = THREADS * PER_THREAD;
        ExecutorService pool = Executors.newFixedThreadPool(THREADS);
        CountDownLatch start = new CountDownLatch(1);
        CountDownLatch done = new CountDownLatch(THREADS);

        try {
            for (int t = 0; t < THREADS; t++) {
                pool.submit(new Runnable() {
                    @Override
                    public void run() {
                        try {
                            start.await();
                            for (int i = 0; i < PER_THREAD; i++) {
                                // Inbound: one decoded frame per update.
                                TrafficStatistic.addReceivedNumber(REQ_CMD);
                                TrafficStatistic.addReceivedBytes(REQ_CMD, BYTES_PER_FRAME);
                                // Outbound: one successfully written frame per update.
                                TrafficStatistic.addSentNumber(RES_CMD);
                                TrafficStatistic.addSentBytes(RES_CMD, BYTES_PER_FRAME);
                            }
                        } catch (InterruptedException e) {
                            Thread.currentThread().interrupt();
                        } finally {
                            done.countDown();
                        }
                    }
                });
            }

            start.countDown();
            assertTrue(done.await(60, TimeUnit.SECONDS));
        } finally {
            pool.shutdown();
            pool.awaitTermination(30, TimeUnit.SECONDS);
        }

        Map<Integer, Integer> receivedNumbers = TrafficStatistic.showReceivedNumbers();
        Map<Integer, Long> receivedBytes = TrafficStatistic.showReceivedBytes();
        Map<Integer, Integer> sentNumbers = TrafficStatistic.showSentNumbers();
        Map<Integer, Long> sentBytes = TrafficStatistic.showSentBytes();

        assertEquals("received count must equal every decoded frame update",
                Integer.valueOf(totalUpdates), receivedNumbers.get(REQ_CMD));
        assertEquals("received bytes must equal frames * frame bytes",
                Long.valueOf((long) totalUpdates * BYTES_PER_FRAME), receivedBytes.get(REQ_CMD));

        assertEquals("sent count must equal every successful outbound update",
                Integer.valueOf(totalUpdates), sentNumbers.get(RES_CMD));
        assertEquals("sent bytes must equal frames * frame bytes",
                Long.valueOf((long) totalUpdates * BYTES_PER_FRAME), sentBytes.get(RES_CMD));

        // The two message types are accounted independently.
        assertEquals(null, sentNumbers.get(REQ_CMD));
        assertEquals(null, receivedNumbers.get(RES_CMD));
    }

    @Test
    public void defaultObserver_delegatesToStatistic() {
        TrafficStatistic.resetReceivedBytes();
        TrafficStatistic.resetSentBytes();

        DefaultTrafficObserver observer = DefaultTrafficObserver.INSTANCE;
        observer.onInbound(88001, 120);
        observer.onInbound(88001, 30);
        observer.onOutbound(88002, 40);

        assertEquals(Integer.valueOf(2), TrafficStatistic.showReceivedNumbers().get(88001));
        assertEquals(Long.valueOf(150L), TrafficStatistic.showReceivedBytes().get(88001));
        assertEquals(Integer.valueOf(1), TrafficStatistic.showSentNumbers().get(88002));
        assertEquals(Long.valueOf(40L), TrafficStatistic.showSentBytes().get(88002));
    }
}
