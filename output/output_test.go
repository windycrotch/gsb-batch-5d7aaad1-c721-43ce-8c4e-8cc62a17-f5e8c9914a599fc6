package output

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

// chdir switches to dir for the duration of the test and restores the original
// working directory on cleanup. The CSV handler writes files relative to the
// working directory, so tests need an isolated directory.
func chdir(t *testing.T, dir string) {
	t.Helper()

	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}

	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restoring working directory: %v", err)
		}
	})
}

func ctyRow(a, b string) map[string]cty.Value {
	return map[string]cty.Value{
		"a": cty.StringVal(a),
		"b": cty.StringVal(b),
	}
}

// TestCsvAppendsAcrossRuns verifies that a resumed run appends to an existing
// CSV instead of truncating it or duplicating the header. This is the output
// side of resumable collection: the file must already contain exactly the
// confirmed blocks when a new run starts.
func TestCsvAppendsAcrossRuns(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	handler := NewCsvHandler()

	// First run: create the file with a header and one row.
	if err := handler.AddCsv("q", ctyRow("x", "y")); err != nil {
		t.Fatalf("AddCsv: %v", err)
	}

	w := handler.files["q"]
	if err := w.Write([]string{"1", "2"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.Flush()
	if err := handler.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	first, err := os.ReadFile(filepath.Join(dir, "q.csv"))
	if err != nil {
		t.Fatalf("reading csv: %v", err)
	}

	// Second run: the file exists, so no new header is written and rows are
	// appended.
	handler2 := NewCsvHandler()
	if err := handler2.AddCsv("q", ctyRow("x", "y")); err != nil {
		t.Fatalf("AddCsv on existing file: %v", err)
	}

	if err := handler2.files["q"].Write([]string{"3", "4"}); err != nil {
		t.Fatalf("append Write: %v", err)
	}
	if err := handler2.Close(); err != nil {
		t.Fatalf("Close second: %v", err)
	}

	second, err := os.ReadFile(filepath.Join(dir, "q.csv"))
	if err != nil {
		t.Fatalf("reading csv after resume: %v", err)
	}

	if len(second) <= len(first) {
		t.Fatalf("resumed run did not append: before=%d after=%d", len(first), len(second))
	}

	// Exactly one header line must be present.
	content := string(second)
	headerLine := "a,b"
	headerCount := 0
	for i := 0; i+len(headerLine) <= len(content); i++ {
		if content[i:i+len(headerLine)] == headerLine {
			headerCount++
		}
	}

	if headerCount != 1 {
		t.Fatalf("expected exactly 1 header, found %d in:\n%s", headerCount, content)
	}
}

func TestCsvNewFileGetsHeader(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	handler := NewCsvHandler()
	if err := handler.AddCsv("fresh", ctyRow("a", "b")); err != nil {
		t.Fatalf("AddCsv: %v", err)
	}
	if err := handler.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "fresh.csv"))
	if err != nil {
		t.Fatalf("reading csv: %v", err)
	}

	if got := string(data); got != "a,b\n" {
		t.Fatalf("new file should contain only the header, got %q", got)
	}
}

func TestHandleResultPropagatesCsvError(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)

	handler := NewOutputHandler().WithCsv(NewCsvHandler())
	t.Cleanup(func() { _ = handler.Close() })

	// A healthy first write creates the file and header.
	if err := handler.HandleResult("q", ctyRow("a", "b")); err != nil {
		t.Fatalf("first HandleResult: %v", err)
	}

	// Close the underlying file out from under the handler to force a write
	// failure, then confirm the error bubbles up instead of being swallowed.
	if err := handler.csv.Close(); err != nil {
		t.Fatalf("Close csv: %v", err)
	}

	// Re-create a handler whose writer points at a closed file to reliably
	// trigger a write error.
	bad := NewOutputHandler().WithCsv(NewCsvHandler())
	if err := bad.csv.AddCsv("q", ctyRow("a", "b")); err != nil {
		t.Fatalf("AddCsv: %v", err)
	}

	handle := bad.csv.handles["q"]
	if err := handle.Close(); err != nil {
		t.Fatalf("closing handle: %v", err)
	}

	// Writing to a closed file must surface an error so the block is not
	// confirmed by the runner.
	err := bad.HandleResult("q", ctyRow("1", "2"))
	if err == nil {
		t.Fatal("write to closed file should return an error")
	}
}

func TestClosedHandlerRejectsWrites(t *testing.T) {
	handler := NewOutputHandler().WithStdOut()
	if err := handler.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := handler.HandleResult("q", ctyRow("a", "b")); err != ErrOutputClosed {
		t.Fatalf("expected ErrOutputClosed, got %v", err)
	}
}
