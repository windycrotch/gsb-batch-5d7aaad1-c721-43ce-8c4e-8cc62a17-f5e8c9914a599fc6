package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/chainbound/apollo/output"
	"github.com/chainbound/apollo/runner"
	"github.com/chainbound/apollo/state"
	"github.com/chainbound/apollo/types"
	"github.com/zclconf/go-cty/cty"
)

// csvWriter adapts the real output.OutputHandler to runner.ResultWriter,
// exercising the production CSV path end to end.
type csvWriter struct {
	handler *output.OutputHandler
}

func (w *csvWriter) Write(_ string, result types.CallResult) error {
	row := map[string]cty.Value{
		"block": cty.NumberUIntVal(result.BlockNumber),
		"idx":   cty.NumberUIntVal(uint64(result.LogIndex)),
	}

	return w.handler.HandleResult("e2e_query", row)
}

// staticCollector returns a fixed set of events, optionally failing once.
type staticCollector struct {
	mu       sync.Mutex
	events   []types.CallResult
	failOnce bool
	failed   bool
}

func (c *staticCollector) CollectWindow(ctx context.Context, _ string, from, to uint64) ([]types.CallResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.failOnce && !c.failed && from <= 7 && 7 <= to {
		c.failed = true
		return nil, errors.New("simulated RPC failure")
	}

	var out []types.CallResult
	for _, e := range c.events {
		if e.BlockNumber >= from && e.BlockNumber <= to {
			out = append(out, e)
		}
	}

	return out, nil
}

func TestEndToEndResumeProducesNoDuplicateRows(t *testing.T) {
	workDir := t.TempDir()
	chdirE2E(t, workDir)

	progressDir := filepath.Join(workDir, "progress")

	allEvents := []types.CallResult{
		{QueryName: "e2e_query", Type: types.Event, BlockNumber: 2, LogIndex: 0},
		{QueryName: "e2e_query", Type: types.Event, BlockNumber: 7, LogIndex: 0},
		{QueryName: "e2e_query", Type: types.Event, BlockNumber: 7, LogIndex: 1},
	}

	// --- First process: collector fails on the window containing block 7. ---
	store1, err := state.OpenStore(progressDir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	out1 := output.NewOutputHandler().WithCsv(output.NewCsvHandler())
	collector1 := &staticCollector{events: allEvents, failOnce: true}

	r1 := runner.NewHistoricalRunner(collector1, &csvWriter{handler: out1}, store1)
	err = r1.Run(context.Background(), "key", "e2e_query", 1, 10, 3)
	if err == nil {
		t.Fatal("expected the first run to surface the simulated failure")
	}

	if err := out1.Close(); err != nil {
		t.Fatalf("Close out1: %v", err)
	}

	if err := store1.Close(); err != nil {
		t.Fatalf("Close store1: %v", err)
	}

	// Only block 2 could have been written; block 7's window failed.
	rowsAfterFirst := readCsvRows(t, filepath.Join(workDir, "e2e_query.csv"))
	if len(rowsAfterFirst) != 2 { // header + one data row
		t.Fatalf("after first run expected header + 1 row, got %d lines: %v", len(rowsAfterFirst), rowsAfterFirst)
	}

	// --- Second process: reopen everything like a fresh invocation. ---
	store2, err := state.OpenStore(progressDir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}

	// Windows [1,3] and [4,6] completed (block 2 is in the first one); the
	// window containing block 7 failed, so progress stops at 6 — the block
	// immediately before the first unconfirmed one.
	if got := store2.LastConfirmed("key"); got != 6 {
		t.Fatalf("persisted progress = %d, want 6 (block 7 window unconfirmed)", got)
	}

	out2 := output.NewOutputHandler().WithCsv(output.NewCsvHandler())
	collector2 := &staticCollector{events: allEvents}

	r2 := runner.NewHistoricalRunner(collector2, &csvWriter{handler: out2}, store2)
	if err := r2.Run(context.Background(), "key", "e2e_query", 1, 10, 3); err != nil {
		t.Fatalf("resume run: %v", err)
	}

	if err := out2.Close(); err != nil {
		t.Fatalf("Close out2: %v", err)
	}

	if err := store2.Close(); err != nil {
		t.Fatalf("Close store2: %v", err)
	}

	rowsAfterResume := readCsvRows(t, filepath.Join(workDir, "e2e_query.csv"))

	// One header plus the three events; block 2 is not duplicated and the two
	// block-7 events are both present.
	if len(rowsAfterResume) != 4 {
		t.Fatalf("after resume expected header + 3 rows, got %d lines: %v", len(rowsAfterResume), rowsAfterResume)
	}

	header := rowsAfterResume[0]
	blockCol := indexOf(t, header, "block")
	idxCol := indexOf(t, header, "idx")

	// The data rows, in the deterministic block/index order. Column lookup goes
	// through the header because map iteration makes its layout unspecified.
	wantData := [][2]string{{"2", "0"}, {"7", "0"}, {"7", "1"}}
	for i, want := range wantData {
		got := rowsAfterResume[i+1]
		if got[blockCol] != want[0] || got[idxCol] != want[1] {
			t.Fatalf("row %d = %v, want block=%s idx=%s", i+1, got, want[0], want[1])
		}
	}

	// Final progress covers the whole range.
	store3, err := state.OpenStore(progressDir)
	if err != nil {
		t.Fatalf("reopen store for final check: %v", err)
	}
	defer store3.Close()

	if got := store3.LastConfirmed("key"); got != 10 {
		t.Fatalf("final progress = %d, want 10", got)
	}
}

func indexOf(t *testing.T, header []string, name string) int {
	t.Helper()

	for i, h := range header {
		if h == name {
			return i
		}
	}

	t.Fatalf("column %q not found in header %v", name, header)
	return -1
}

func readCsvRows(t *testing.T, path string) [][]string {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading csv: %v", err)
	}

	// Minimal CSV split sufficient for the simple two-column fixture.
	lines := splitLines(string(data))
	rows := make([][]string, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}

		rows = append(rows, splitComma(line))
	}

	return rows
}

func splitLines(s string) []string {
	var lines []string
	start := 0

	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}

	if start < len(s) {
		lines = append(lines, s[start:])
	}

	return lines
}

func splitComma(s string) []string {
	var fields []string
	start := 0

	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			fields = append(fields, s[start:i])
			start = i + 1
		}
	}

	fields = append(fields, s[start:])
	return fields
}

func chdirE2E(t *testing.T, dir string) {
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
			t.Fatalf("restore wd: %v", err)
		}
	})
}
