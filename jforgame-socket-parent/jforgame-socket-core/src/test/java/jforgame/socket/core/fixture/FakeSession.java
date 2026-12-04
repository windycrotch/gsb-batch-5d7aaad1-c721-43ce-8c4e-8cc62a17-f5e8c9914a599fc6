package jforgame.socket.core.fixture;

import jforgame.socket.core.protocol.message.SocketDataFrame;
import jforgame.socket.core.session.IdSession;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * In-memory {@link IdSession} for unit tests. Records every outgoing packet
 * (unwrapping {@link SocketDataFrame}) and every attribute mutation, and tracks
 * whether {@link #close()} was called so tests can prove exception handling
 * never closes the session.
 */
public class FakeSession implements IdSession {

    /** A recorded outgoing packet. */
    public static final class SentPacket {
        private final int index;
        private final Object message;

        public SentPacket(int index, Object message) {
            this.index = index;
            this.message = message;
        }

        public int getIndex() {
            return index;
        }

        public Object getMessage() {
            return message;
        }
    }

    private final String id = UUID.randomUUID().toString().replace("-", "");

    /** Logical session key used by sharded schedulers; default 0. */
    private long sessionKey;

    private String ownerId;

    private final Map<String, Object> attrs = new ConcurrentHashMap<>();

    private final List<SentPacket> sentPackets = Collections.synchronizedList(new ArrayList<SentPacket>());

    private final AtomicInteger closeCount = new AtomicInteger();

    private volatile boolean closed;

    public FakeSession() {
        this(0L);
    }

    public FakeSession(long sessionKey) {
        this.sessionKey = sessionKey;
    }

    public long getSessionKey() {
        return sessionKey;
    }

    public void setSessionKey(long sessionKey) {
        this.sessionKey = sessionKey;
    }

    public List<SentPacket> getSentPackets() {
        return sentPackets;
    }

    public int getSentCount() {
        return sentPackets.size();
    }

    public int getCloseCount() {
        return closeCount.get();
    }

    public boolean isClosed() {
        return closed;
    }

    public List<String> getAttributeKeys() {
        return new ArrayList<String>(attrs.keySet());
    }

    @Override
    public String getId() {
        return id;
    }

    @Override
    public String getOwnerId() {
        return ownerId;
    }

    @Override
    public void setOwnerId(String ownerId) {
        this.ownerId = ownerId;
    }

    @Override
    public void send(Object packet) {
        if (packet instanceof SocketDataFrame) {
            SocketDataFrame frame = (SocketDataFrame) packet;
            sentPackets.add(new SentPacket(frame.getIndex(), frame.getMessage()));
        } else {
            sentPackets.add(new SentPacket(0, packet));
        }
    }

    @Override
    public void sendAndClose(Object packet) throws IOException {
        send(packet);
        close();
    }

    @Override
    public InetSocketAddress getRemoteAddress() {
        return new InetSocketAddress("127.0.0.1", 12345);
    }

    @Override
    public String getRemoteIP() {
        return "127.0.0.1";
    }

    @Override
    public int getRemotePort() {
        return 12345;
    }

    @Override
    public InetSocketAddress getLocalAddress() {
        return new InetSocketAddress("127.0.0.1", 8080);
    }

    @Override
    public String getLocalIP() {
        return "127.0.0.1";
    }

    @Override
    public int getLocalPort() {
        return 8080;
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
        closed = true;
        closeCount.incrementAndGet();
    }
}
