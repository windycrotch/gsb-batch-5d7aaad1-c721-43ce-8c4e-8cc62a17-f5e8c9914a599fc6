package jforgame.socket.netty;

import jforgame.socket.core.protocol.annotation.MessageMeta;

/**
 * Self-made Netty test request message. The body codec carries {@link #mode}
 * as UTF-8 payload; the frame index carries the request sequence.
 */
@MessageMeta(cmd = NettyReq.CMD)
public class NettyReq implements TextPayloadMessage {

    public static final int CMD = 6001;

    private int seq;
    private String mode = "normal";

    public NettyReq() {
    }

    public NettyReq(int seq, String mode) {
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
    public String getPayload() {
        // The tiny text codec carries both identity fields so a decoded request
        // reconstructs seq and mode exactly as the sender built it.
        return seq + "|" + (mode == null ? "" : mode);
    }

    @Override
    public void setPayload(String payload) {
        if (payload == null) {
            this.mode = null;
            return;
        }
        int sep = payload.indexOf('|');
        if (sep >= 0) {
            try {
                this.seq = Integer.parseInt(payload.substring(0, sep));
            } catch (NumberFormatException ignored) {
                // keep default seq if the prefix is not numeric
            }
            this.mode = payload.substring(sep + 1);
        } else {
            this.mode = payload;
        }
    }
}
