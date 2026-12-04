package jforgame.socket.core.fixture;

import jforgame.socket.core.protocol.annotation.MessageMeta;

/**
 * Self-made response message returned by {@link SampleController}.
 */
@MessageMeta(cmd = SampleMessages.RES_CMD)
public class SampleResponse {

    private String echo;

    public SampleResponse() {
    }

    public SampleResponse(String echo) {
        this.echo = echo;
    }

    public String getEcho() {
        return echo;
    }

    public void setEcho(String echo) {
        this.echo = echo;
    }

    @Override
    public String toString() {
        return "SampleResponse{echo='" + echo + '\'' + '}';
    }
}
