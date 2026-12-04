package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"
)

// Log levels, compatible with the previous -loglevel flag values.
const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

func nameToLevel(name string) int {
	switch name {
	case "debug":
		return levelDebug
	case "info":
		return levelInfo
	case "warn":
		return levelWarn
	case "error":
		return levelError
	}
	return -1
}

type logger struct {
	mu     sync.Mutex
	level  int
	std    *log.Logger
	file   *os.File
	fileLg *log.Logger
}

var glog = &logger{}

// initLogger configures the global logger. When noPrint is false logs go to
// stdout; when noLogFile is false logs are also appended to
// log/<prefix>_YYYY-MM-DD.log.
func initLogger(level int, prefix string, noLogFile, noPrint bool) {
	glog.mu.Lock()
	defer glog.mu.Unlock()
	glog.level = level
	if !noPrint {
		glog.std = log.New(os.Stdout, prefix+" ", log.LstdFlags|log.Lmicroseconds)
	}
	if !noLogFile {
		if err := os.MkdirAll("log", 0o755); err == nil {
			name := fmt.Sprintf("%s_%s.log", prefix, time.Now().Format("2006-01-02"))
			if f, err := os.OpenFile(filepath.Join("log", name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				glog.file = f
				glog.fileLg = log.New(f, prefix+" ", log.LstdFlags|log.Lmicroseconds)
			}
		}
	}
}

func (l *logger) output(level int, tag, format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if level < l.level {
		return
	}
	msg := fmt.Sprintf("["+tag+"] "+format, args...)
	if l.std != nil {
		_ = l.std.Output(3, msg)
	}
	if l.fileLg != nil {
		_ = l.fileLg.Output(3, msg)
	}
}

func logDebug(format string, args ...interface{}) { glog.output(levelDebug, "DEBUG", format, args...) }
func logInfo(format string, args ...interface{})  { glog.output(levelInfo, "INFO", format, args...) }
func logWarn(format string, args ...interface{})  { glog.output(levelWarn, "WARN", format, args...) }
func logError(format string, args ...interface{}) { glog.output(levelError, "ERROR", format, args...) }

// crashLog recovers from a panic in the calling goroutine and logs it.
// Use as `defer crashLog()`.
func crashLog() {
	if r := recover(); r != nil {
		glog.output(levelError, "ERROR", "panic: %v\n%s", r, debug.Stack())
	}
}
