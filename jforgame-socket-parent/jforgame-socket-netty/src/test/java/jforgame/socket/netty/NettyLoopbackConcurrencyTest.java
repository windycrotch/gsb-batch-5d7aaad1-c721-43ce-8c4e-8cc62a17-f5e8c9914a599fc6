package jforgame.socket.netty;

import io.netty.bootstrap.Bootstrap;
import io.netty.channel.Channel;
import io.netty.channel.ChannelHandlerContext;
import io.netty.channel.ChannelInitializer;
import io.netty.channel.ChannelOption;
import io.netty.channel.EventLoopGroup;
import io.netty.channel.nio.NioEventLoopGroup;
import io.netty.channel.socket.SocketChannel;
import io.netty.channel.socket.nio.NioSocketChannel;
import io.netty.channel.ChannelInboundHandlerAdapter;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.execution.RequestProcessor;
import jforgame.socket.core.monitoring.TrafficStatistic;
import jforgame.socket.core.net.HostAndPort;
import jforgame.socket.core.protocol.message.RequestDataFrame;
import jforgame.socket.core.protocol.message.SocketDataFrame;
import jforgame.socket.core.registry.CommonMessageHandlerRegister;
import jforgame.socket.core.protocol.message.DefaultMessageFactory;
import jforgame.socket.core.support.SessionResponseSender;
import jforgame.socket.netty.server.TcpSocketServer;
import jforgame.socket.netty.server.TcpSocketServerBuilder;
import org.junit.Test;

import java.net.ServerSocket;
import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Set;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertTrue;

/**
 * End-to-end concurrency acceptance over a REAL TCP loopback connection:
 * a built {@link TcpSocketServer} with the real Netty decoder/encoder and the
 * hardened dispatch/processor chain serves M=8 client channels; each client
 * sends K=25 self-made requests cycling through the four branches. Business
 * processing runs on a shared thread pool (the test equivalent of the production
 * sharded scheduler).
 * <p>
 * Verifies:
 * </p>
 * <ul>
 *     <li>exactly the normal requests get responses over the socket, with correct
 *     index/content and no cross-session mixing;</li>
 *     <li>server-side cleanup finalization total equals the request count once;</li>
 *     <li>the server never closes a session due to failures (session events counter);</li>
 *     <li>traffic statistics line up across the real wire: request frames
 *     received by server == sent by clients; response frames sent by server ==
 *     received by clients; failed branches add no response counts.</li>
 * </ul>
 */
public class NettyLoopbackConcurrencyTest {

    private static final int CLIENT_COUNT = 8;
    private static final int PER_CLIENT = 25;
    private static final int TOTAL = CLIENT_COUNT * PER_CLIENT;
    private static final String[] MODES = {"normal", "empty", "reject", "boom"};

    private TcpSocketServer server;
    private EventLoopGroup clientGroup;
    private ExecutorService businessPool;

    private static int freePort() throws Exception {
        ServerSocket probe = new ServerSocket(0);
        try {
            return probe.getLocalPort();
        } finally {
            probe.close();
        }
    }

    /** Client-side collector counting response frames and correlating indexes. */
    private static final class ClientCollector extends ChannelInboundHandlerAdapter {
        private final CountDownLatch responseLatch;
        private final Set<Integer> responseIndexes;
        private final List<String> responseContents;
        private final List<Throwable> clientErrors;

        ClientCollector(CountDownLatch responseLatch, Set<Integer> responseIndexes,
                        List<String> responseContents, List<Throwable> clientErrors) {
            this.responseLatch = responseLatch;
            this.responseIndexes = responseIndexes;
            this.responseContents = responseContents;
            this.clientErrors = clientErrors;
        }

        @Override
        public void channelRead(ChannelHandlerContext ctx, Object msg) {
            if (msg instanceof RequestDataFrame) {
                RequestDataFrame frame = (RequestDataFrame) msg;
                responseIndexes.add(frame.getHeader().getIndex());
                if (frame.getMessage() instanceof NettyRes) {
                    responseContents.add(((NettyRes) frame.getMessage()).getContent());
                }
                responseLatch.countDown();
            }
        }

        @Override
        public void exceptionCaught(ChannelHandlerContext ctx, Throwable cause) {
            clientErrors.add(cause);
            ctx.close();
        }
    }

    @Test(timeout = 240_000)
    public void multipleSessions_concurrentRequests_fourBranches_statsAlign_andSessionsStayOpen() throws Exception {
        final int expectedResponses = TOTAL / MODES.length; // every 4th request is "normal"

        DefaultMessageFactory factory = new DefaultMessageFactory();
        factory.registerMessage(NettyReq.CMD, NettyReq.class);
        factory.registerMessage(NettyRes.CMD, NettyRes.class);
        TextPayloadCodec codec = new TextPayloadCodec();

        NettyTestFixtures.Controller controller = new NettyTestFixtures.Controller();
        CommonMessageHandlerRegister register =
                new CommonMessageHandlerRegister(Collections.singletonList(controller), factory);

        final CountDownLatch cleanupLatch = new CountDownLatch(TOTAL);
        final NettyTestFixtures.LeaseInterceptor cleanup = new NettyTestFixtures.LeaseInterceptor(cleanupLatch);
        final NettyTestFixtures.RejectInterceptor reject = new NettyTestFixtures.RejectInterceptor();
        final NettyTestFixtures.ErrorRecorder errors = new NettyTestFixtures.ErrorRecorder();

        businessPool = Executors.newFixedThreadPool(16, r -> {
            Thread t = new Thread(r, "netty-loopback-business");
            t.setDaemon(true);
            return t;
        });

        final RequestProcessor processor = new RequestProcessor(
                SessionResponseSender.INSTANCE, cleanup, reject, errors);

        NettyTestFixtures.TestDispatcher dispatcher = NettyTestFixtures.buildDispatcher(
                factory, register, new jforgame.socket.core.dispatch.RequestScheduler() {
                    @Override
                    public void schedule(final jforgame.socket.core.session.IdSession session,
                                         final RequestContext context) {
                        businessPool.submit(new Runnable() {
                            @Override
                            public void run() {
                                processor.process(session, context);
                            }
                        });
                    }
                });

        int port = freePort();
        TrafficStatistic.resetReceivedBytes();
        TrafficStatistic.resetSentBytes();

        server = TcpSocketServerBuilder.newBuilder()
                .bindingPort(HostAndPort.valueOf(port))
                .setMessageFactory(factory)
                .setMessageCodec(codec)
                .setSocketIoDispatcher(dispatcher)
                .build();
        server.start();

        clientGroup = new NioEventLoopGroup(CLIENT_COUNT);
        Bootstrap bootstrap = new Bootstrap();
        bootstrap.group(clientGroup)
                .channel(NioSocketChannel.class)
                .option(ChannelOption.CONNECT_TIMEOUT_MILLIS, 5000)
                .handler(new ChannelInitializer<SocketChannel>() {
                    @Override
                    protected void initChannel(SocketChannel ch) {
                        ch.pipeline().addLast("clientDecoder", new DefaultProtocolDecoder(factory, codec));
                        ch.pipeline().addLast("clientEncoder", new DefaultProtocolEncoder(factory, codec));
                    }
                });

        CountDownLatch responseLatch = new CountDownLatch(expectedResponses);
        Set<Integer> responseIndexes = ConcurrentHashMap.newKeySet();
        List<String> responseContents = Collections.synchronizedList(new ArrayList<String>());
        List<Throwable> clientErrors = Collections.synchronizedList(new ArrayList<Throwable>());

        List<Channel> clients = new ArrayList<Channel>();
        try {
            for (int c = 0; c < CLIENT_COUNT; c++) {
                Channel channel = bootstrap.connect("127.0.0.1", port).sync().channel();
                // Each channel gets its own collector but shares the correlation state.
                channel.pipeline().addLast("clientCollector",
                        new ClientCollector(responseLatch, responseIndexes, responseContents, clientErrors));
                clients.add(channel);
            }

            // Send all requests; global seq drives the cyclic branch and the unique index.
            for (int c = 0; c < CLIENT_COUNT; c++) {
                Channel channel = clients.get(c);
                for (int k = 0; k < PER_CLIENT; k++) {
                    final int seq = c * PER_CLIENT + k;
                    String mode = MODES[seq % MODES.length];
                    NettyReq request = new NettyReq(seq, mode);
                    channel.writeAndFlush(SocketDataFrame.withIndex(seq, request));
                }
            }

            assertTrue("all normal responses must arrive at clients",
                    responseLatch.await(120, TimeUnit.SECONDS));
            assertTrue("server-side cleanup must run once per request",
                    cleanupLatch.await(120, TimeUnit.SECONDS));

            // Give asynchronous codec accounting a brief moment to settle, then assert exact totals.
            awaitStatCount(NettyReq.CMD, true, TOTAL);
            awaitStatCount(NettyRes.CMD, true, expectedResponses);
            awaitStatCount(NettyReq.CMD, false, TOTAL);
            awaitStatCount(NettyRes.CMD, false, expectedResponses);

            // Response correlation: exactly the normal indexes, each with its own content.
            assertEquals(expectedResponses, responseIndexes.size());
            for (int seq = 0; seq < TOTAL; seq++) {
                if (seq % MODES.length == 0) {
                    assertTrue("missing response for normal seq=" + seq, responseIndexes.contains(seq));
                } else {
                    assertTrue("failed/rejected/empty seq=" + seq + " must not get a response",
                            !responseIndexes.contains(seq));
                }
            }
            assertEquals(expectedResponses, responseContents.size());
            for (String content : responseContents) {
                assertTrue(content.contains("mode=normal"));
            }
            assertTrue("no client-side decode/handler errors: " + clientErrors, clientErrors.isEmpty());

            // Server-side branch/cleanup totals.
            assertEquals(TOTAL, cleanup.afterCount.get());
            assertEquals(TOTAL, cleanup.cleanedContexts.size());
            assertEquals(TOTAL / MODES.length, reject.rejectCount.get());
            assertEquals(TOTAL / MODES.length, errors.errorCount.get());
            assertEquals(TOTAL - TOTAL / MODES.length, controller.invokeCount.get());

            // All client sessions are still open and the server never closed one.
            for (Channel channel : clients) {
                assertTrue("client channel must stay active", channel.isActive());
            }
            assertEquals(CLIENT_COUNT, dispatcher.sessionCreatedCount.get());
            assertEquals("controller/filter failures must not close sessions",
                    0L, dispatcher.sessionClosedCount.get());
        } finally {
            for (Channel channel : clients) {
                try {
                    channel.close().syncUninterruptibly();
                } catch (Exception ignore) {
                    // best effort cleanup
                }
            }
            if (clientGroup != null) {
                clientGroup.shutdownGracefully(0, 1, TimeUnit.SECONDS);
            }
            if (server != null) {
                server.shutdown();
            }
            if (businessPool != null) {
                businessPool.shutdown();
                businessPool.awaitTermination(10, TimeUnit.SECONDS);
            }
            TrafficStatistic.resetReceivedBytes();
            TrafficStatistic.resetSentBytes();
        }
    }

    /** Polls the static traffic statistic until the expected count appears or the deadline passes. */
    private static void awaitStatCount(int cmd, boolean inbound, int expected) throws InterruptedException {
        long deadline = System.currentTimeMillis() + 15_000;
        while (System.currentTimeMillis() < deadline) {
            Integer actual = inbound
                    ? TrafficStatistic.showReceivedNumbers().get(cmd)
                    : TrafficStatistic.showSentNumbers().get(cmd);
            if (actual != null && actual == expected) {
                return;
            }
            Thread.sleep(50);
        }
        Integer actual = inbound
                ? TrafficStatistic.showReceivedNumbers().get(cmd)
                : TrafficStatistic.showSentNumbers().get(cmd);
        assertEquals("traffic count for cmd=" + cmd + (inbound ? " inbound" : " outbound"),
                Integer.valueOf(expected), actual);
    }
}
