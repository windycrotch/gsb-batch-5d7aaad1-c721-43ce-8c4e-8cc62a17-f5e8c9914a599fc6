// Package store implements a sharded concurrent in-memory key-value store.
//
// AOF format:
// The Append-Only File is a sequence of RESP arrays, one per mutating command.
// Each array contains the command name and its arguments as bulk strings.
// On startup the AOF is replayed by parsing each RESP array and invoking the
// corresponding store method, reconstructing the dataset.
//
// Expiration encoding:
// New writes record the *absolute* expiration instant with Redis-compatible
// absolute-time modifiers, e.g.
//
//	SET key value PXAT 1733400000123   (Unix milliseconds)
//	PEXPIREAT key 1733400000123
//
// This is what makes TTL survive a restart unchanged: replay restores the
// exact deadline instead of re-deriving a relative TTL from the original
// request. Legacy files written by older versions use relative forms
// ("SET key value EX <seconds>"); those are still accepted and replayed with
// their historical best-effort semantics.
package store

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// ErrAOFClosed is returned when an operation is attempted on a closed writer.
var ErrAOFClosed = fmt.Errorf("aof writer is closed")

// FsyncPolicy controls the durability/performance trade-off for AOF writes.
type FsyncPolicy int

const (
	// FsyncAlways fsyncs after every write. Highest durability, lowest throughput.
	FsyncAlways FsyncPolicy = iota
	// FsyncEverySec fsyncs once per second via a background goroutine.
	FsyncEverySec
	// FsyncNo lets the operating system handle flushing. Highest throughput.
	FsyncNo
)

func (p FsyncPolicy) String() string {
	switch p {
	case FsyncAlways:
		return "always"
	case FsyncEverySec:
		return "everysec"
	case FsyncNo:
		return "no"
	default:
		return "unknown"
	}
}

// AOFWriter handles append-only file operations. It is safe for concurrent use.
//
// All writes go through mu; the background fsync goroutine (FsyncEverySec)
// and Close/Replace lifecycle share the same lock and a WaitGroup so that a
// rewrite swap can never close a file while a write or fsync is in flight.
type AOFWriter struct {
	filename  string
	policy    FsyncPolicy
	mu        sync.Mutex
	file      *os.File
	writer    *bufio.Writer
	stopBg    chan struct{}
	bgWG      sync.WaitGroup
	closeOnce sync.Once
	closed    atomic.Bool
}

// NewAOFWriter creates a new AOF writer for the given file with the specified
// fsync policy. If policy is FsyncEverySec, a background goroutine is started
// to flush and sync the file once per second.
func NewAOFWriter(filename string, policy FsyncPolicy) (*AOFWriter, error) {
	file, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open AOF file: %w", err)
	}

	w := &AOFWriter{
		file:     file,
		writer:   bufio.NewWriterSize(file, 64*1024),
		filename: filename,
		policy:   policy,
		stopBg:   make(chan struct{}),
	}

	if policy == FsyncEverySec {
		w.bgWG.Add(1)
		go w.backgroundFsync()
	}

	return w, nil
}

func (w *AOFWriter) backgroundFsync() {
	defer w.bgWG.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopBg:
			return
		case <-ticker.C:
			w.mu.Lock()
			if w.writer != nil {
				if err := w.writer.Flush(); err != nil {
					slog.Warn("aof background fsync: failed to flush", "error", err)
				}
			}
			if w.file != nil {
				if err := w.file.Sync(); err != nil {
					slog.Warn("aof background fsync: failed to sync", "error", err)
				}
			}
			w.mu.Unlock()
		}
	}
}

// AppendBytes appends already-encoded RESP bytes to the AOF. Every append is
// flushed to the OS immediately; with FsyncAlways the file is also fsynced.
func (w *AOFWriter) AppendBytes(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed.Load() || w.writer == nil || w.file == nil {
		return ErrAOFClosed
	}

	if _, err := w.writer.Write(data); err != nil {
		return fmt.Errorf("failed to write operation: %w", err)
	}

	if err := w.writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush operation: %w", err)
	}

	if w.policy == FsyncAlways {
		if err := w.file.Sync(); err != nil {
			return fmt.Errorf("failed to sync operation: %w", err)
		}
	}

	return nil
}

// LogOperation appends a RESP-encoded command to the AOF. LogOperation is
// safe for concurrent use.
func (w *AOFWriter) LogOperation(cmd []string) error {
	return w.AppendBytes(resp.FormatCommand(cmd))
}

// Sync flushes buffered data and fsyncs the underlying file.
func (w *AOFWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.writer != nil {
		if err := w.writer.Flush(); err != nil {
			return err
		}
	}
	if w.file != nil {
		return w.file.Sync()
	}
	return nil
}

// Close flushes any buffered data, fsyncs and closes the underlying file,
// and stops the background fsync goroutine. It is safe to call multiple times.
func (w *AOFWriter) Close() error {
	var closeErr error
	w.closeOnce.Do(func() {
		w.closed.Store(true)
		close(w.stopBg)
		// Wait for the background fsync goroutine to leave its ticker branch
		// (and release w.mu) before closing the file.
		w.bgWG.Wait()

		w.mu.Lock()
		defer w.mu.Unlock()

		if w.writer != nil {
			if err := w.writer.Flush(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
		if w.file != nil {
			if err := w.file.Sync(); err != nil && closeErr == nil {
				closeErr = err
			}
			if err := w.file.Close(); err != nil && closeErr == nil {
				closeErr = err
			}
			w.file = nil
			w.writer = nil
		}
	})
	return closeErr
}

// Filename returns the path to the AOF file.
func (w *AOFWriter) Filename() string {
	return w.filename
}

// FsyncPolicy returns the current durability policy of the writer.
func (w *AOFWriter) FsyncPolicy() FsyncPolicy {
	return w.policy
}

// formatAOFValue renders a store value as the string argument used in AOF
// commands. The Kache data model treats KV values as strings; non-string
// values produced through internal APIs are rendered canonically.
func formatAOFValue(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// EncodeSetCommand builds the canonical AOF command for a SET. When exp is
// non-nil the absolute expiration instant is recorded with PXAT (Unix
// milliseconds), so replaying the AOF restores the exact deadline instead of
// resetting a relative TTL.
func EncodeSetCommand(key, value string, exp *time.Time) []string {
	cmd := make([]string, 0, 6)
	cmd = append(cmd, "SET", key, value)
	if exp != nil {
		cmd = append(cmd, "PXAT", strconv.FormatInt(exp.UnixMilli(), 10))
	}
	return cmd
}

// EncodeExpireAtCommand builds the canonical AOF command for an absolute TTL
// change (PEXPIREAT with Unix milliseconds).
func EncodeExpireAtCommand(key string, at time.Time) []string {
	return []string{"PEXPIREAT", key, strconv.FormatInt(at.UnixMilli(), 10)}
}

// LoadAOF replays operations from the AOF file to reconstruct the store state.
// It parses RESP arrays from the file and invokes the corresponding store
// methods (SET, DEL, HSET, LPUSH, etc.). If the file does not exist, LoadAOF
// returns nil without error. Legacy relative-TTL forms (SET ... EX/PX and
// EXPIREAT/PEXPIREAT) are understood alongside the current absolute PXAT form.
func (s *Store) LoadAOF(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to open AOF file: %w", err)
	}
	defer file.Close()

	// Replay must never append back into the AOF (the writer is enabled only
	// after loading in the server bootstrap).
	s.replaying.Store(true)
	defer s.replaying.Store(false)

	reader := bufio.NewReader(file)
	count := 0
	for {
		value, err := resp.Parse(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to parse AOF entry: %w", err)
		}

		if value.Type != resp.Array {
			continue
		}

		args := make([]string, len(value.Array))
		for i, v := range value.Array {
			args[i] = v.Str
		}

		if len(args) == 0 {
			continue
		}

		count++
		s.replayCommand(args)
	}

	slog.Info("aof file loaded", "commands", count, "path", filename, "component", "aof")
	return nil
}

// replayCommand applies a single parsed AOF command to the store. Errors in
// individual commands are logged but do not abort the replay, so a single
// unusual record can never prevent startup.
func (s *Store) replayCommand(args []string) {
	cmd := strings.ToUpper(args[0])
	fail := func(format string, a ...any) {
		slog.Warn("aof replay: "+format, append([]any{"command", cmd}, a...)...)
	}

	switch cmd {
	case "SET":
		s.replaySet(args)
	case "DEL":
		if len(args) >= 2 {
			if _, err := s.Del(args[1:]...); err != nil {
				fail("failed to execute DEL: %v", err)
			}
		}
	case "HSET":
		if len(args) >= 4 {
			if _, err := s.HSet(args[1], args[2], args[3]); err != nil {
				fail("failed to execute HSET: %v", err)
			}
		}
	case "HDEL":
		if len(args) >= 3 {
			if _, err := s.HDel(args[1], args[2:]...); err != nil {
				fail("failed to execute HDEL: %v", err)
			}
		}
	case "INCR":
		if len(args) >= 2 {
			if _, err := s.Incr(args[1]); err != nil {
				fail("failed to execute INCR: %v", err)
			}
		}
	case "EXPIRE":
		if len(args) >= 3 {
			seconds, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fail("invalid EXPIRE seconds %q: %v", args[2], err)
				return
			}
			s.Expire(args[1], time.Duration(seconds)*time.Second)
		}
	case "PEXPIRE":
		if len(args) >= 3 {
			millis, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fail("invalid PEXPIRE millis %q: %v", args[2], err)
				return
			}
			s.Expire(args[1], time.Duration(millis)*time.Millisecond)
		}
	case "EXPIREAT":
		if len(args) >= 3 {
			seconds, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fail("invalid EXPIREAT timestamp %q: %v", args[2], err)
				return
			}
			s.ExpireAt(args[1], time.Unix(seconds, 0))
		}
	case "PEXPIREAT":
		if len(args) >= 3 {
			millis, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				fail("invalid PEXPIREAT timestamp %q: %v", args[2], err)
				return
			}
			s.ExpireAt(args[1], time.UnixMilli(millis))
		}
	case "PERSIST":
		if len(args) >= 2 {
			s.Persist(args[1])
		}
	case "LPUSH":
		if len(args) >= 3 {
			if _, err := s.LPush(args[1], args[2:]...); err != nil {
				fail("failed to execute LPUSH: %v", err)
			}
		}
	case "RPUSH":
		if len(args) >= 3 {
			if _, err := s.RPush(args[1], args[2:]...); err != nil {
				fail("failed to execute RPUSH: %v", err)
			}
		}
	case "LPOP":
		if len(args) >= 2 {
			if _, err := s.LPop(args[1]); err != nil {
				fail("failed to execute LPOP: %v", err)
			}
		}
	case "RPOP":
		if len(args) >= 2 {
			if _, err := s.RPop(args[1]); err != nil {
				fail("failed to execute RPOP: %v", err)
			}
		}
	case "LTRIM":
		if len(args) >= 4 {
			start, _ := strconv.Atoi(args[2])
			stop, _ := strconv.Atoi(args[3])
			if err := s.LTrim(args[1], start, stop); err != nil {
				fail("failed to execute LTRIM: %v", err)
			}
		}
	default:
		// Unknown commands are ignored during replay so forward-compatible
		// or vendored AOF records never block startup.
		slog.Debug("aof replay: skipping unknown command", "command", cmd)
	}
}

// replaySet handles every SET spelling found in AOF files:
//
//	SET key value
//	SET key value EX <seconds>      (legacy relative)
//	SET key value PX <millis>       (legacy relative)
//	SET key value EXAT <unix-sec>   (absolute)
//	SET key value PXAT <unix-ms>    (current absolute encoding)
func (s *Store) replaySet(args []string) {
	if len(args) < 3 {
		return
	}
	key, val := args[1], args[2]

	var expiry *time.Time
	if len(args) >= 5 {
		mode := strings.ToUpper(args[3])
		n, err := strconv.ParseInt(args[4], 10, 64)
		if err != nil {
			slog.Warn("aof replay: invalid SET expiry value", "mode", args[3], "value", args[4], "error", err)
			if err := s.Set(key, val, nil); err != nil {
				slog.Warn("aof replay: failed to execute SET", "key", key, "error", err)
			}
			return
		}

		var at time.Time
		now := time.Now()
		switch mode {
		case "EX":
			at = now.Add(time.Duration(n) * time.Second)
		case "PX":
			at = now.Add(time.Duration(n) * time.Millisecond)
		case "EXAT":
			at = time.Unix(n, 0)
		case "PXAT":
			at = time.UnixMilli(n)
		default:
			slog.Warn("aof replay: unsupported SET expiry modifier, treating as plain SET", "mode", mode)
			if err := s.Set(key, val, nil); err != nil {
				slog.Warn("aof replay: failed to execute SET", "key", key, "error", err)
			}
			return
		}
		expiry = &at
	}

	// Never resurrect a key whose absolute deadline has already passed.
	if expiry != nil && !expiry.After(time.Now()) {
		return
	}

	if err := s.Set(key, val, expiry); err != nil {
		slog.Warn("aof replay: failed to execute SET", "key", key, "error", err)
	}
}

// EnableAOF creates a new AOFWriter and attaches it to the store.
// Subsequent mutating operations will be logged to the AOF.
func (s *Store) EnableAOF(filename string, policy FsyncPolicy) error {
	writer, err := NewAOFWriter(filename, policy)
	if err != nil {
		return err
	}
	s.aof.Store(writer)
	slog.Info("aof persistence enabled", "path", filename, "fsync_policy", policy.String(), "component", "aof")
	return nil
}

// DisableAOF closes the current AOF writer and detaches it from the store.
func (s *Store) DisableAOF() error {
	if w := s.aof.Load(); w != nil {
		if err := w.Close(); err != nil {
			return err
		}
	}
	s.aof.Store(nil)
	return nil
}
