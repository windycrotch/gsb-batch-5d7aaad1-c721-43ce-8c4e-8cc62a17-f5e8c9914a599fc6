package jforgame.socket.netty;

import jforgame.socket.core.monitoring.MessageTrafficObserver;

import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;

/**
 * Recording {@link MessageTrafficObserver} used to assert exactly-once
 * outbound/inbound observation at the codec boundary.
 */
public class RecordingTrafficObserver implements MessageTrafficObserver {

    public static final class Event {
        public final int cmd;
        public final int bytes;
        public final boolean inbound;

        Event(boolean inbound, int cmd, int bytes) {
            this.inbound = inbound;
            this.cmd = cmd;
            this.bytes = bytes;
        }
    }

    public final List<Event> events = new ArrayList<Event>();
    public final AtomicLong inboundCalls = new AtomicLong();
    public final AtomicLong outboundCalls = new AtomicLong();

    @Override
    public synchronized void onInbound(int cmd, int bytes) {
        inboundCalls.incrementAndGet();
        events.add(new Event(true, cmd, bytes));
    }

    @Override
    public synchronized void onOutbound(int cmd, int bytes) {
        outboundCalls.incrementAndGet();
        events.add(new Event(false, cmd, bytes));
    }

    public synchronized List<Event> outboundEvents() {
        List<Event> result = new ArrayList<Event>();
        for (Event e : events) {
            if (!e.inbound) {
                result.add(e);
            }
        }
        return result;
    }
}
