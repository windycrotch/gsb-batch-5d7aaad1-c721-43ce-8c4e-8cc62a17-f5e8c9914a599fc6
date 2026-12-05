package log

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// timeFormatOnce guards the global zerolog.TimeFieldFormat, which must only be
// mutated once: NewLogger is called concurrently by independent collection
// goroutines, and reassigning a package-level variable from many goroutines is
// a data race.
var timeFormatOnce sync.Once

// NewLogger builds a logger for the given module. It deliberately creates its
// own logger instead of reconfiguring zerolog's global logger, so concurrent
// callers never race on global state.
func NewLogger(module string) zerolog.Logger {
	timeFormatOnce.Do(func() {
		zerolog.TimeFieldFormat = time.RFC3339Nano
	})

	output := zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: "15:04:05.000"}
	output.FormatMessage = func(i interface{}) string {
		return fmt.Sprintf("%-45s", fmt.Sprintf("[%s] %s", module, i))
	}

	return zerolog.New(output).With().Timestamp().Logger()
}
