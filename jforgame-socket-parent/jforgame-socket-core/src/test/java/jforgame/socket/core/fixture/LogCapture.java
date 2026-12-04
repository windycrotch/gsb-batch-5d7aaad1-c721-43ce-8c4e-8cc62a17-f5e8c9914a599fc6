package jforgame.socket.core.fixture;

import ch.qos.logback.classic.Logger;
import ch.qos.logback.classic.spi.ILoggingEvent;
import ch.qos.logback.core.read.ListAppender;
import org.slf4j.LoggerFactory;

import java.util.List;
import java.util.stream.Collectors;

/**
 * Captures log events emitted through the SLF4J/logback binding during a test
 * so assertions can prove failures are logged (not silently swallowed).
 * Attaches a {@link ListAppender} to the root logger; detach via {@link #close()}.
 */
public class LogCapture implements AutoCloseable {

    private final ListAppender<ILoggingEvent> appender = new ListAppender<>();
    private final Logger rootLogger = (Logger) LoggerFactory.getLogger(Logger.ROOT_LOGGER_NAME);

    public LogCapture() {
        appender.start();
        rootLogger.addAppender(appender);
    }

    public List<ILoggingEvent> getEvents() {
        return appender.list;
    }

    public List<String> getFormattedMessages() {
        return appender.list.stream().map(ILoggingEvent::getFormattedMessage).collect(Collectors.toList());
    }

    public boolean hasErrorContaining(String fragment) {
        return appender.list.stream()
                .anyMatch(e -> e.getLevel() == ch.qos.logback.classic.Level.ERROR
                        && e.getFormattedMessage() != null
                        && e.getFormattedMessage().contains(fragment));
    }

    public boolean hasErrorWithThrowable(Class<? extends Throwable> type) {
        return appender.list.stream()
                .filter(e -> e.getLevel() == ch.qos.logback.classic.Level.ERROR)
                .anyMatch(e -> e.getThrowableProxy() != null
                        && type.getName().equals(e.getThrowableProxy().getClassName()));
    }

    @Override
    public void close() {
        rootLogger.detachAppender(appender);
        appender.stop();
    }
}
