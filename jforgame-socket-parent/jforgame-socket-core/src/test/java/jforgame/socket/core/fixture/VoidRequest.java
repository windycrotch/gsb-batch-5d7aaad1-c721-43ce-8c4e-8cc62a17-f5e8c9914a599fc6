package jforgame.socket.core.fixture;

import jforgame.socket.core.protocol.annotation.MessageMeta;

/**
 * Self-made request routed to a {@code void} controller method (true empty return).
 */
@MessageMeta(cmd = SampleMessages.VOID_REQ_CMD)
public class VoidRequest {

    private int seq;

    public VoidRequest() {
    }

    public VoidRequest(int seq) {
        this.seq = seq;
    }

    public int getSeq() {
        return seq;
    }

    public void setSeq(int seq) {
        this.seq = seq;
    }
}
