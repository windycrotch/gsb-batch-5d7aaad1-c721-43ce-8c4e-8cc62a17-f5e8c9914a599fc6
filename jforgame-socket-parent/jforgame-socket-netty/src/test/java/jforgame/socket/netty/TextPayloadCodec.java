package jforgame.socket.netty;

import jforgame.codec.MessageCodec;

import java.nio.charset.StandardCharsets;

/**
 * A tiny deterministic {@link MessageCodec} for Netty tests: the message body
 * is just the UTF-8 bytes of its text payload. No framework codec dependency is
 * needed, keeping the tests hermetic.
 */
public class TextPayloadCodec implements MessageCodec {

    /** When true, {@link #encode(Object)} throws to simulate a serialization failure. */
    private volatile boolean failEncode;

    /** When true, {@link #decode(Class, byte[])} throws to simulate a deserialization failure. */
    private volatile boolean failDecode;

    public TextPayloadCodec() {
    }

    public TextPayloadCodec(boolean failEncode) {
        this.failEncode = failEncode;
    }

    public void setFailEncode(boolean failEncode) {
        this.failEncode = failEncode;
    }

    public void setFailDecode(boolean failDecode) {
        this.failDecode = failDecode;
    }

    @Override
    public Object decode(Class<?> clazz, byte[] body) {
        if (failDecode) {
            throw new IllegalStateException("simulated codec decode failure");
        }
        String text = new String(body, StandardCharsets.UTF_8);
        if (TextPayloadMessage.class.isAssignableFrom(clazz)) {
            try {
                TextPayloadMessage message = (TextPayloadMessage) clazz.getDeclaredConstructor().newInstance();
                message.setPayload(text);
                return message;
            } catch (Exception e) {
                throw new IllegalStateException("decode failed for " + clazz, e);
            }
        }
        throw new IllegalArgumentException("unsupported message class: " + clazz);
    }

    @Override
    public byte[] encode(Object message) {
        if (failEncode) {
            throw new IllegalStateException("simulated codec encode failure");
        }
        if (message instanceof TextPayloadMessage) {
            String payload = ((TextPayloadMessage) message).getPayload();
            return payload == null ? new byte[0] : payload.getBytes(StandardCharsets.UTF_8);
        }
        throw new IllegalArgumentException("unsupported message: " + message);
    }
}
