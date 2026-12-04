package jforgame.socket.core.fixture;

import jforgame.socket.core.protocol.annotation.MessageMeta;

/**
 * Self-made request message used by the lifecycle tests.
 * <p>
 * The {@code mode} field drives the branch under test:
 * <ul>
 *     <li>{@code normal} (default): controller returns a response;</li>
 *     <li>{@code empty}: controller returns {@code null};</li>
 *     <li>{@code reject}: a before-execution interceptor rejects the request;</li>
 *     <li>{@code boom}: the controller throws an exception.</li>
 * </ul>
 */
@MessageMeta(cmd = SampleMessages.REQ_CMD)
public class SampleRequest {

    private int seq;

    private String mode = "normal";

    public SampleRequest() {
    }

    public SampleRequest(int seq, String mode) {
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

    @Override
    public String toString() {
        return "SampleRequest{seq=" + seq + ", mode='" + mode + '\'' + '}';
    }
}
