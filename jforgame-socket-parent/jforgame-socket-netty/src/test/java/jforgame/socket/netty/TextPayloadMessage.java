package jforgame.socket.netty;

/**
 * Messages whose body is a single UTF-8 text payload, used by {@link TextPayloadCodec}.
 */
public interface TextPayloadMessage {

    String getPayload();

    void setPayload(String payload);
}
