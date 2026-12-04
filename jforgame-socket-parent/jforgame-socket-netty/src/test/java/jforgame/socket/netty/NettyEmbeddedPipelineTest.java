package jforgame.socket.netty;

import io.netty.buffer.ByteBuf;
import io.netty.buffer.Unpooled;
import io.netty.channel.embedded.EmbeddedChannel;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.dispatch.RequestOutcome;
import jforgame.socket.core.execution.RequestProcessor;
import jforgame.socket.core.monitoring.TrafficStatistic;
import jforgame.socket.core.protocol.message.DefaultMessageHeader;
import jforgame.socket.core.protocol.message.RequestDataFrame;
import jforgame.socket.core.protocol.message.SocketDataFrame;
import jforgame.socket.core.registry.CommonMessageHandlerRegister;
import jforgame.socket.core.protocol.message.DefaultMessageFactory;
import jforgame.socket.core.support.SessionResponseSender;
import org.junit.After;
import org.junit.Test;

import java.nio.charset.StandardCharsets;
import java.util.Map;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

/**
 * Drives the REAL Netty codec + {@link ChannelIoHandler} + dispatch chain +
 * processor stack through an {@link EmbeddedChannel} with self-made messages
 * and controller samples, covering the normal / empty / rejected / exception
 * branches on one channel and the recovery request after the exception.
 * <p>
 * Traffic assertions verify the alignment rule: inbound counts decoded frames,
 * outbound counts only successfully encoded response frames; failed/rejected
 * requests produce no outbound record.
 * </p>
 */
public class NettyEmbeddedPipelineTest {

    private EmbeddedChannel channel;

    @After
    public void tearDown() {
        if (channel != null) {
            channel.finishAndReleaseAll();
        }
        TrafficStatistic.resetReceivedBytes();
        TrafficStatistic.resetSentBytes();
    }

    private DefaultMessageFactory newFactory() {
        DefaultMessageFactory factory = new DefaultMessageFactory();
        factory.registerMessage(NettyReq.CMD, NettyReq.class);
        factory.registerMessage(NettyRes.CMD, NettyRes.class);
        return factory;
    }

    private ByteBuf buildRequestFrame(DefaultMessageFactory factory, TextPayloadCodec codec,
                                     int seq, String mode, int index) {
        byte[] body = codec.encode(new NettyReq(seq, mode));
        int msgLength = DefaultMessageHeader.SIZE + body.length;
        ByteBuf buf = Unpooled.buffer(msgLength);
        buf.writeInt(msgLength);
        buf.writeInt(index);
        buf.writeInt(NettyReq.CMD);
        buf.writeBytes(body);
        return buf;
    }

    private ParsedFrame readResponseFrame(TextPayloadCodec codec) {
        ByteBuf out = channel.readOutbound();
        assertNotNull("expected a response frame", out);
        byte[] headerBytes = new byte[DefaultMessageHeader.SIZE];
        out.readBytes(headerBytes);
        DefaultMessageHeader header = new DefaultMessageHeader();
        header.read(headerBytes);
        int bodyLength = header.getMsgLength() - DefaultMessageHeader.SIZE;
        byte[] body = new byte[bodyLength];
        out.readBytes(body);
        out.release();
        NettyRes response = (NettyRes) codec.decode(NettyRes.class, body);
        return new ParsedFrame(header, response);
    }

    private static final class ParsedFrame {
        final DefaultMessageHeader header;
        final NettyRes response;

        ParsedFrame(DefaultMessageHeader header, NettyRes response) {
            this.header = header;
            this.response = response;
        }
    }

    @Test
    public void fourBranchesThroughRealNettyPipeline_statsAligned_channelRecovers() {
        DefaultMessageFactory factory = newFactory();
        TextPayloadCodec codec = new TextPayloadCodec();
        TrafficStatistic.resetReceivedBytes();
        TrafficStatistic.resetSentBytes();

        NettyTestFixtures.Controller controller = new NettyTestFixtures.Controller();
        CommonMessageHandlerRegister register =
                new CommonMessageHandlerRegister(java.util.Collections.singletonList(controller), factory);

        NettyTestFixtures.LeaseInterceptor cleanup = new NettyTestFixtures.LeaseInterceptor();
        NettyTestFixtures.RejectInterceptor reject = new NettyTestFixtures.RejectInterceptor();
        NettyTestFixtures.ErrorRecorder errors = new NettyTestFixtures.ErrorRecorder();

        final RequestProcessor processor = new RequestProcessor(
                SessionResponseSender.INSTANCE, cleanup, reject, errors);

        NettyTestFixtures.TestDispatcher dispatcher = NettyTestFixtures.buildDispatcher(
                factory, register, new jforgame.socket.core.dispatch.RequestScheduler() {
                    @Override
                    public void schedule(jforgame.socket.core.session.IdSession session, RequestContext context) {
                        // Deterministic inline business execution for the embedded test.
                        processor.process(session, context);
                    }
                });

        channel = new EmbeddedChannel(
                new DefaultProtocolDecoder(factory, codec),
                new DefaultProtocolEncoder(factory, codec),
                new ChannelIoHandler(dispatcher));

        // Bind the framework session exactly as ChannelIoHandler.channelActive would.
        NSession session = new NSession(channel);
        channel.attr(ChannelUtils.SESSION_KEY).set(session);

        String[] modes = {"normal", "empty", "reject", "boom", "normal"};
        long expectedInboundBytes = 0;
        long expectedOutboundBytes = 0;
        int responseFrames = 0;

        for (int i = 0; i < modes.length; i++) {
            int seq = i + 1;
            String mode = modes[i];
            ByteBuf frame = buildRequestFrame(factory, codec, seq, mode, seq);
            int frameLength = frame.readableBytes();
            expectedInboundBytes += frameLength;

            channel.writeInbound(frame);

            if ("normal".equals(mode)) {
                ParsedFrame parsed = readResponseFrame(codec);
                assertEquals("response cmd must be the registered response type",
                        NettyRes.CMD, parsed.header.getCmd());
                assertEquals("response must echo the request index", seq, parsed.header.getIndex());
                String expectedContent = "echo:mode=normal,seq=" + seq + ",index=" + seq;
                assertEquals("response content/type must remain unchanged",
                        expectedContent, parsed.response.getContent());
                expectedOutboundBytes += parsed.header.getMsgLength();
                responseFrames++;
            } else {
                assertNull("no outbound response for mode=" + mode, channel.readOutbound());
            }

            assertTrue("channel must stay active after every branch", channel.isActive());
        }

        // Branch counters: the controller is reached by normal#1, empty#2
        // (returns null), boom#4 (throws) and the recovery normal#5; the
        // rejected request is stopped by the interceptor before the controller.
        assertEquals(2, responseFrames);
        assertEquals(4, controller.invokeCount.get());
        assertEquals(1, reject.rejectCount.get());
        assertEquals(1, errors.errorCount.get());
        assertEquals("every request finalized with cleanup exactly once", 5L, cleanup.afterCount.get());
        assertEquals(5, cleanup.cleanedContexts.size());

        // Session temporary leases all released (NSession.attrs is accessible
        // because the test lives in the same package).
        for (Map.Entry<String, Object> entry : session.attrs.entrySet()) {
            assertTrue("lease attribute left behind: " + entry.getKey(),
                    !entry.getKey().startsWith("TEMP_LEASE_"));
        }

        // Traffic alignment with the global default observer used by both codecs.
        Map<Integer, Integer> receivedNumbers = TrafficStatistic.showReceivedNumbers();
        Map<Integer, Long> receivedBytes = TrafficStatistic.showReceivedBytes();
        Map<Integer, Integer> sentNumbers = TrafficStatistic.showSentNumbers();
        Map<Integer, Long> sentBytes = TrafficStatistic.showSentBytes();

        assertEquals(Integer.valueOf(5), receivedNumbers.get(NettyReq.CMD));
        assertEquals(Long.valueOf(expectedInboundBytes), receivedBytes.get(NettyReq.CMD));
        assertEquals(Integer.valueOf(2), sentNumbers.get(NettyRes.CMD));
        assertEquals(Long.valueOf(expectedOutboundBytes), sentBytes.get(NettyRes.CMD));
        // Failed/rejected/empty requests never create a response outbound record.
        assertNull(sentNumbers.get(NettyReq.CMD));
        assertNull(receivedNumbers.get(NettyRes.CMD));

        channel.close();
    }

    @Test
    public void encoder_countsOutboundOnlyAfterSuccessfulEncode_andExactlyOnce() throws Exception {
        DefaultMessageFactory factory = newFactory();
        TextPayloadCodec codec = new TextPayloadCodec();
        RecordingTrafficObserver observer = new RecordingTrafficObserver();
        // Same-package direct call to the encoder's encode boundary; ctx is unused by the implementation.
        DefaultProtocolEncoder encoder = new DefaultProtocolEncoder(factory, codec, observer);

        ByteBuf out = Unpooled.buffer();
        try {
            NettyRes response = new NettyRes("ok");
            encoder.encode(null, SocketDataFrame.withIndex(3, response), out);

            int writtenBytes = out.readableBytes();
            int expectedBytes = DefaultMessageHeader.SIZE + "ok".getBytes(StandardCharsets.UTF_8).length;
            assertEquals(expectedBytes, writtenBytes);
            assertEquals(1, observer.outboundCalls.get());
            RecordingTrafficObserver.Event event = observer.outboundEvents().get(0);
            assertEquals(NettyRes.CMD, event.cmd);
            assertEquals(writtenBytes, event.bytes);
        } finally {
            out.release();
        }

        // A codec failure happens before any frame bytes are produced and must not
        // trigger an outbound count (the encoder logs and isolates the failure).
        codec.setFailEncode(true);
        ByteBuf failedOut = Unpooled.buffer();
        try {
            encoder.encode(null, SocketDataFrame.withIndex(4, new NettyRes("bad")), failedOut);
            assertEquals("no partial frame may be written on encode failure", 0, failedOut.readableBytes());
            assertEquals("failed encode must not count outbound", 1L, observer.outboundCalls.get());
        } finally {
            failedOut.release();
        }
    }

    @Test
    public void decoder_countsInboundOnlyAfterSuccessfulDecode() {
        DefaultMessageFactory factory = newFactory();

        // Good frame: counted and emitted as a RequestDataFrame.
        TextPayloadCodec goodCodec = new TextPayloadCodec();
        RecordingTrafficObserver observer = new RecordingTrafficObserver();
        EmbeddedChannel decChannel = new EmbeddedChannel(
                new DefaultProtocolDecoder(factory, goodCodec, 4096, observer));
        try {
            ByteBuf frame = buildRequestFrame(factory, goodCodec, 1, "normal", 1);
            decChannel.writeInbound(frame);
            Object inbound = decChannel.readInbound();
            assertTrue(inbound instanceof RequestDataFrame);
            assertEquals(1, observer.inboundCalls.get());
            assertEquals(NettyReq.CMD, observer.events.get(0).cmd);
        } finally {
            decChannel.finishAndReleaseAll();
        }

        // Undecodable frame: the decode exception propagates and no inbound count is recorded.
        TextPayloadCodec badCodec = new TextPayloadCodec();
        badCodec.setFailDecode(true);
        RecordingTrafficObserver badObserver = new RecordingTrafficObserver();
        EmbeddedChannel badChannel = new EmbeddedChannel(
                new DefaultProtocolDecoder(factory, badCodec, 4096, badObserver));
        try {
            ByteBuf badFrame = buildRequestFrame(factory, new TextPayloadCodec(), 2, "normal", 2);
            boolean threw = false;
            try {
                badChannel.writeInbound(badFrame);
            } catch (RuntimeException expected) {
                threw = true;
            }
            assertTrue("decode failure must surface to the IO exception path", threw);
            assertEquals("a frame that fails object decode must not count as inbound traffic",
                    0L, badObserver.inboundCalls.get());
        } finally {
            badChannel.finishAndReleaseAll();
        }
    }
}
