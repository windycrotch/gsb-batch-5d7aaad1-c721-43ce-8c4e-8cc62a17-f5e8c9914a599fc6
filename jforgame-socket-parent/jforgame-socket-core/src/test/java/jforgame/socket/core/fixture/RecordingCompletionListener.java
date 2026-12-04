package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.RequestCompletionListener;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.session.IdSession;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Thread-safe completion listener recording every terminal notification.
 * Optionally backs a {@link CountDownLatch} so concurrency tests can wait for
 * all requests to finalize.
 */
public class RecordingCompletionListener implements RequestCompletionListener {

    private final AtomicLong count = new AtomicLong();
    private final Set<RequestContext> completedContexts = Collections.newSetFromMap(new ConcurrentHashMap<RequestContext, Boolean>());
    private final List<RequestOutcome> outcomes = Collections.synchronizedList(new ArrayList<RequestOutcome>());
    private final CountDownLatch latch;

    public RecordingCompletionListener() {
        this(null);
    }

    public RecordingCompletionListener(CountDownLatch latch) {
        this.latch = latch;
    }

    @Override
    public void onCompleted(IdSession session, RequestContext context, RequestOutcome outcome) {
        count.incrementAndGet();
        completedContexts.add(context);
        outcomes.add(outcome);
        if (latch != null) {
            latch.countDown();
        }
    }

    public long getCount() {
        return count.get();
    }

    public Set<RequestContext> getCompletedContexts() {
        return completedContexts;
    }

    public List<RequestOutcome> getOutcomes() {
        return outcomes;
    }

    public long countOutcome(RequestOutcome outcome) {
        return outcomes.stream().filter(o -> o == outcome).count();
    }
}
