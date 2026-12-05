package output

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/chainbound/apollo/db"
	"github.com/chainbound/apollo/generate"
	"github.com/chainbound/apollo/log"
	"github.com/rs/zerolog"
	"github.com/zclconf/go-cty/cty"
)

// ErrOutputClosed is returned when a result is written after the handler has
// been closed.
var ErrOutputClosed = errors.New("output handler is closed")

type OutputHandler struct {
	// mu serializes writes. A block's events must land in every output without
	// interleaving with events of other blocks/queries, and CSV/DB handles are
	// not safe to mutate concurrently on their own.
	mu     sync.Mutex
	stdout bool
	csv    *CsvHandler
	db     *db.DB
	closed bool
	// tables keeps track of which tables have been created
	tables map[string]bool
	logger zerolog.Logger
}

func NewOutputHandler() *OutputHandler {
	handler := &OutputHandler{
		tables: make(map[string]bool),
		logger: log.NewLogger("output"),
	}

	return handler
}

func (o *OutputHandler) WithDB(db *db.DB) *OutputHandler {
	o.logger.Trace().Str("name", db.Settings.Name).Msg("running with db output")
	o.db = db
	return o
}

func (o *OutputHandler) WithStdOut() *OutputHandler {
	o.logger.Trace().Msg("running with stdout output")
	o.stdout = true
	return o
}

func (o *OutputHandler) WithCsv(csv *CsvHandler) *OutputHandler {
	o.logger.Trace().Msg("running with csv output")
	o.csv = csv
	return o
}

func (o *OutputHandler) LogMap(m map[string]cty.Value) {
	fmt.Println()
	for k, v := range convertCtyMap(m) {
		o.logger.Info().Msg(fmt.Sprintf("%s: %s", k, v))
	}
}

func convertCtyMap(m map[string]cty.Value) map[string]string {
	new := make(map[string]string)
	for k, v := range m {
		switch v.Type() {
		case cty.Number:
			new[k] = v.AsBigFloat().String()

		case cty.String:
			new[k] = v.AsString()
		}
	}

	return new
}

// HandleResult takes a map of the final results (from the `save` block), and writes
// it to the preferred output options. If DB output is selected, it will create
// the table if it doesn't exist yet. If CSV is selected, it will append to the
// file, creating it (with a header) on the first write.
//
// The write is atomic with respect to progress tracking at the block level: it
// returns an error if any output fails, and the caller must not confirm the
// block in that case.
func (o *OutputHandler) HandleResult(name string, res map[string]cty.Value) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed {
		return ErrOutputClosed
	}

	if o.stdout {
		o.LogMap(res)
	}

	strRes := convertCtyMap(res)

	if o.db != nil {
		if ok := o.tables[name]; !ok {
			err := o.db.CreateTable(context.Background(), name, res)
			if err != nil {
				return err
			}

			o.tables[name] = true
		}

		if err := o.db.InsertResult(name, strRes); err != nil {
			return err
		}
	}

	if o.csv != nil {
		csvWriter, ok := o.csv.files[name]
		if !ok {
			err := o.csv.AddCsv(name, res)
			if err != nil {
				return err
			}

			csvWriter = o.csv.files[name]
		}

		err := csvWriter.Write(o.csv.generateCsvEntry(name, strRes))
		if err != nil {
			return err
		}

		// Flush every record so that a completed write is durable before the
		// block gets confirmed. Without this, buffered rows could be lost on a
		// hard kill while the progress file already advanced past the block.
		csvWriter.Flush()
		if err := csvWriter.Error(); err != nil {
			return fmt.Errorf("flushing csv for query %q: %w", name, err)
		}
	}

	return nil
}

// Close flushes and closes every output that owns open resources. It must be
// called once at the end of the run. Pending CSV buffers are flushed so that
// the last confirmed blocks are not lost.
func (o *OutputHandler) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.closed = true

	if o.csv != nil {
		if err := o.csv.Close(); err != nil {
			return err
		}
	}

	return nil
}

type CsvHandler struct {
	// headers maps queries to header names, for matching
	headers map[string][]string
	// files maps queries to csv writers
	files map[string]*csv.Writer
	// handles keeps the underlying files so they can be closed on shutdown.
	handles map[string]*os.File
	mu      sync.Mutex
}

func NewCsvHandler() *CsvHandler {
	return &CsvHandler{
		headers: make(map[string][]string),
		files:   make(map[string]*csv.Writer),
		handles: make(map[string]*os.File),
	}
}

// AddCsv opens the CSV file for a query in append mode. If the file already
// exists (e.g. a previous run wrote part of the range before being
// interrupted), rows are appended instead of truncating it, and the header is
// only written for freshly created files. This is what makes resuming a run
// safe: the output file already contains exactly the confirmed blocks.
func (c *CsvHandler) AddCsv(name string, cols map[string]cty.Value) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	header := generate.GenerateCsvHeader(cols)
	fileName := name + ".csv"

	f, err := os.OpenFile(fileName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}

	w := csv.NewWriter(f)

	// Only write the header when the file was actually created by us. An
	// existing, non-empty file already has one.
	if info.Size() == 0 {
		if err := w.Write(header); err != nil {
			f.Close()
			return err
		}
		w.Flush()
		if err := w.Error(); err != nil {
			f.Close()
			return err
		}
	}

	c.files[name] = w
	c.headers[name] = header
	c.handles[name] = f

	return nil
}

// Close flushes every writer and closes the underlying files.
func (c *CsvHandler) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	var firstErr error
	for name, w := range c.files {
		w.Flush()
		if err := w.Error(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("flushing csv for query %q: %w", name, err)
		}

		if f, ok := c.handles[name]; ok {
			if err := f.Close(); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("closing csv for query %q: %w", name, err)
			}
		}
	}

	return firstErr
}

func (c *CsvHandler) generateCsvEntry(name string, res map[string]string) []string {
	header := c.headers[name]
	entries := make([]string, len(header))

	// This loop makes sure the entries (which are not of a set order)
	// are written in the correct order determined by the header.
	for k, v := range res {
		for i, h := range header {
			if k == h {
				entries[i] = fmt.Sprint(v)
			}
		}
	}

	return entries
}
