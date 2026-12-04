package jforgame.socket.netty;

import jforgame.socket.core.protocol.annotation.MessageMeta;

/**
 * Self-made Netty test response message.
 */
@MessageMeta(cmd = NettyRes.CMD)
public class NettyRes implements TextPayloadMessage {

    public static final int CMD = 6002;

    private String content;

    public NettyRes() {
    }

    public NettyRes(String content) {
        this.content = content;
    }

    public String getContent() {
        return content;
    }

    public void setContent(String content) {
        this.content = content;
    }

    @Override
    public String getPayload() {
        return content;
    }

    @Override
    public void setPayload(String payload) {
        this.content = payload;
    }
}
