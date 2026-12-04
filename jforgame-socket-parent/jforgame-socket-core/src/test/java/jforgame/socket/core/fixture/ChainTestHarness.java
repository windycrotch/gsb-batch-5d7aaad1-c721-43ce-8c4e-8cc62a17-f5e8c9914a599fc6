package jforgame.socket.core.fixture;

import jforgame.socket.core.dispatch.ChainedMessageDispatcher;
import jforgame.socket.core.dispatch.PreprocessingIoMessageFilter;
import jforgame.socket.core.dispatch.RequestContext;
import jforgame.socket.core.execution.RequestProcessor;
import jforgame.socket.core.protocol.message.DefaultMessageHeader;
import jforgame.socket.core.protocol.message.MessageHeader;
import jforgame.socket.core.registry.CommonMessageHandlerRegister;
import jforgame.socket.core.protocol.message.DefaultMessageFactory;
import jforgame.socket.core.support.SessionResponseSender;

import java.util.Collections;

/**
 * Test harness assembling the real dispatch chain and processor with the
 * self-made messages and controller:
 * <pre>
 *   ChannelIoHandler (simulated) -> ChainedMessageDispatcher
 *       -> PreprocessingIoMessageFilter (route + bind params)
 *       -> scheduling filter -> RequestProcessor (inline on caller thread)
 *              -> LeaseCleanupInterceptor -> ModeRejectInterceptor
 *              -> SampleController
 *              -> SessionResponseSender -> FakeSession
 * </pre>
 * The scheduling filter invokes the processor synchronously so branch
 * assertions are deterministic; the dedicated concurrency tests exercise real
 * thread pools/schedulers separately.
 */
public class ChainTestHarness {

    public final DefaultMessageFactory messageFactory = new DefaultMessageFactory();
    public final SampleController controller = new SampleController();
    public final CommonMessageHandlerRegister register;

    public final LeaseCleanupInterceptor cleanupInterceptor = new LeaseCleanupInterceptor();
    public final ModeRejectInterceptor rejectInterceptor = new ModeRejectInterceptor();
    public final RecordingExceptionInterceptor errorInterceptor = new RecordingExceptionInterceptor();

    public final RequestProcessor processor;
    public final ChainedMessageDispatcher dispatcher;

    public ChainTestHarness() {
        messageFactory.registerMessage(SampleMessages.REQ_CMD, SampleRequest.class);
        messageFactory.registerMessage(SampleMessages.RES_CMD, SampleResponse.class);
        messageFactory.registerMessage(SampleMessages.VOID_REQ_CMD, VoidRequest.class);

        register = new CommonMessageHandlerRegister(Collections.singletonList(controller), messageFactory);

        processor = new RequestProcessor(SessionResponseSender.INSTANCE,
                cleanupInterceptor, rejectInterceptor, errorInterceptor);

        dispatcher = new TestChainDispatcher();
        dispatcher.addIoFilter(new PreprocessingIoMessageFilter(messageFactory, register));
        dispatcher.addIoFilter((session, context) -> {
            // In tests the "business thread" is the caller; production wiring
            // replaces this with RequestScheduler.schedule(...).
            processor.process(session, context);
            return true;
        });
    }

    /** Result of a dispatched request, exposing the context and its completion recorder. */
    public static final class Result {
        public final RequestContext context;
        public final RecordingCompletionListener completion;

        Result(RequestContext context, RecordingCompletionListener completion) {
            this.context = context;
            this.completion = completion;
        }
    }

    /** Builds a request context with the standard 12-byte header metadata. */
    public RequestContext newContext(FakeSession session, Object request, int cmd, int index) {
        RequestContext context = new RequestContext();
        context.setSession(session);
        context.setRequest(request);
        MessageHeader header = new DefaultMessageHeader();
        header.setCmd(cmd);
        header.setIndex(index);
        header.setMsgLength(DefaultMessageHeader.SIZE);
        context.setHeader(header);
        return context;
    }

    /** Dispatches a {@link SampleRequest} through the full chain and returns the result. */
    public Result dispatchSample(FakeSession session, int seq, String mode, int index) {
        SampleRequest request = new SampleRequest(seq, mode);
        RequestContext context = newContext(session, request, SampleMessages.REQ_CMD, index);
        RecordingCompletionListener completion = new RecordingCompletionListener();
        context.addCompletionListener(completion);
        dispatcher.dispatch(session, context);
        return new Result(context, completion);
    }

    /** Dispatches a {@link VoidRequest} through the full chain. */
    public Result dispatchVoid(FakeSession session, int seq, int index) {
        VoidRequest request = new VoidRequest(seq);
        RequestContext context = newContext(session, request, SampleMessages.VOID_REQ_CMD, index);
        RecordingCompletionListener completion = new RecordingCompletionListener();
        context.addCompletionListener(completion);
        dispatcher.dispatch(session, context);
        return new Result(context, completion);
    }
}
