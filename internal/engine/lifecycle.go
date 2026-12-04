package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// txDirName holds private per-attempt staging trees and rename-aside backups.
// It is hidden from every phase reader (they walk named phase directories).
const txDirName = ".tx"

var txAttemptSeq atomic.Int64

// PhaseEnv is handed to a transactional phase's work function.
type PhaseEnv struct {
	runDir string
	state  *State
	timer  *PhaseTimer
	stage  string
	writer CurrentPhase
}

func (e *PhaseEnv) RunDir() string       { return e.runDir }
func (e *PhaseEnv) State() *State        { return e.state }
func (e *PhaseEnv) Timer() *PhaseTimer   { return e.timer }
func (e *PhaseEnv) Writer() CurrentPhase { return e.writer }

// StageRoot is the private directory the phase's products are written under;
// it is discarded on failure and swapped into the phase directory on success.
func (e *PhaseEnv) StageRoot() string { return e.stage }

type PhaseOptions struct {
	Script string
	// Prepare mutates the loaded state before the phase runs (e.g. platform,
	// scope, redacted invocation). Its changes are persisted with the record.
	Prepare func(*State)
}

type PhaseWork func(ctx context.Context, env *PhaseEnv) error

// OutputDir is the on-disk directory a phase commits its products to. Phases
// without a run-directory output of their own return "".
func (p Phase) OutputDir() string {
	switch p.Name {
	case DirCollect, DirNormalize, DirScan, DirGraph:
		return p.Name
	default:
		return ""
	}
}

// RunPhase runs one pipeline phase with crash-safe advancement of the watermark.
//
// The phase's products are written into a private staging tree. The watermark
// in _meta.json advances only after that tree is fully written and atomically
// swapped into the phase directory. Cancellation or failure discards the staging
// tree, leaves the previous committed phase directory (and every upstream
// product) untouched, and persists a failed record whose watermark is rolled
// back below the phase. Downstream epochs are invalidated at the commit point,
// so a failed re-run never destroys the last good downstream directories.
//
// Every transition for a run directory holds the exclusive run lock for its
// whole duration, serializing concurrent executions in-process and across
// processes; the OS lock is released automatically if a process dies.
func RunPhase(ctx context.Context, runDir string, p Phase, opts PhaseOptions, work PhaseWork) (PhaseRecord, error) {
	if opts.Script == "" {
		opts.Script = p.Name
	}

	lock, err := AcquireRunLock(ctx, runDir)
	if err != nil {
		return PhaseRecord{}, err
	}
	defer func() { _ = lock.Release() }()

	if err := recoverTx(runDir); err != nil {
		return PhaseRecord{}, fmt.Errorf("recover interrupted transaction: %w", err)
	}

	state, err := LoadState(runDir)
	if err != nil {
		return PhaseRecord{}, err
	}
	if err := state.CheckPhase(p); err != nil {
		return PhaseRecord{}, err
	}
	if opts.Prepare != nil {
		opts.Prepare(state)
	}

	attempt := fmt.Sprintf("%s-%d-%d", sanitizeAttempt(p.Name), os.Getpid(), txAttemptSeq.Add(1))
	stageRoot := filepath.Join(runDir, txDirName, attempt)
	if err := os.MkdirAll(stageRoot, 0o755); err != nil {
		return PhaseRecord{}, err
	}

	env := &PhaseEnv{
		runDir: runDir,
		state:  state,
		timer:  StartPhaseTimer(p, opts.Script),
		stage:  stageRoot,
		writer: CurrentPhase{RunDir: stageRoot},
	}

	workErr := work(ctx, env)
	rec := env.timer.Stop(workErr)

	if workErr != nil {
		discardStage(runDir, stageRoot)
		return persistFailed(runDir, state, rec, workErr)
	}

	dir := p.OutputDir()
	if dir != "" {
		if commitErr := commitPhaseDir(runDir, stageRoot, dir); commitErr != nil {
			discardStage(runDir, stageRoot)
			rec.Failed = true
			rec.Errors = append(rec.Errors, commitErr.Error())
			return persistFailed(runDir, state, rec, commitErr)
		}
	}

	// Invalidate downstream epochs only once this phase's new products are
	// committed. Under the run lock this cannot race another execution's writes.
	if staleErr := ClearStale(runDir, state, p); staleErr != nil {
		discardStage(runDir, stageRoot)
		rec.Failed = true
		rec.Errors = append(rec.Errors, staleErr.Error())
		return persistFailed(runDir, state, rec, staleErr)
	}

	state.RecordPhase(rec)
	if err := state.Save(runDir); err != nil {
		return rec, fmt.Errorf("save state: %w", err)
	}
	discardStage(runDir, stageRoot)
	return rec, nil
}

// discardStage removes the attempt staging tree and the .tx root when empty.
// RunPhase holds the exclusive run lock, so no other attempt can have created
// entries under .tx concurrently.
func discardStage(runDir, stageRoot string) {
	_ = os.RemoveAll(stageRoot)
	_ = os.Remove(filepath.Join(runDir, txDirName))
}

func persistFailed(runDir string, state *State, rec PhaseRecord, cause error) (PhaseRecord, error) {
	state.RecordPhase(rec)
	if err := state.Save(runDir); err != nil {
		return rec, errors.Join(cause, fmt.Errorf("save state: %w", err))
	}
	return rec, cause
}

// commitPhaseDir replaces runDir/dir with the staged <stageRoot>/<dir> tree.
// The previous directory is renamed into the tx area first; if the staged rename
// fails it is renamed back, so the committed phase directory is never left
// missing or half-replaced.
func commitPhaseDir(runDir, stageRoot, dir string) error {
	staged := filepath.Join(stageRoot, dir)
	if _, err := os.Stat(staged); err != nil {
		return fmt.Errorf("staged %s output: %w", dir, err)
	}

	final := filepath.Join(runDir, dir)
	backup := filepath.Join(stageRoot, dir+".old")

	switch _, err := os.Stat(final); {
	case err == nil:
		if err := os.Rename(final, backup); err != nil {
			return fmt.Errorf("move previous %s aside: %w", dir, err)
		}
	case errors.Is(err, os.ErrNotExist):
		// Nothing to back up.
	default:
		return err
	}

	if err := os.Rename(staged, final); err != nil {
		if _, statErr := os.Stat(backup); statErr == nil {
			if rbErr := os.Rename(backup, final); rbErr != nil {
				return fmt.Errorf("commit %s: %w (rollback failed: %v)", dir, err, rbErr)
			}
		}
		return fmt.Errorf("commit %s: %w", dir, err)
	}

	_ = os.RemoveAll(backup)
	return nil
}

// recoverTx reconciles leftovers from a process that died inside a commit. The
// caller holds the exclusive run lock, so every .tx entry belongs to a dead
// execution. A rename-aside backup whose final directory is missing is restored
// first; the remaining staging tree is discarded (its watermark never advanced).
func recoverTx(runDir string) error {
	tx := filepath.Join(runDir, txDirName)
	entries, err := os.ReadDir(tx)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, attempt := range entries {
		if !attempt.IsDir() {
			continue
		}
		attemptDir := filepath.Join(tx, attempt.Name())
		backs, err := os.ReadDir(attemptDir)
		if err != nil {
			return err
		}
		for _, b := range backs {
			if !strings.HasSuffix(b.Name(), ".old") {
				continue
			}
			dir := strings.TrimSuffix(b.Name(), ".old")
			final := filepath.Join(runDir, dir)
			if _, err := os.Stat(final); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Rename(filepath.Join(attemptDir, b.Name()), final); err != nil {
				return fmt.Errorf("restore %s: %w", dir, err)
			}
		}
		if err := os.RemoveAll(attemptDir); err != nil {
			return err
		}
	}
	return os.Remove(tx)
}

func sanitizeAttempt(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "phase"
	}
	return b.String()
}
