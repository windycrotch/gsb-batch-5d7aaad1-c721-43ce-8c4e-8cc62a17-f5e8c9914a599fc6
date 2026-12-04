package gitlab

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/praetorian-inc/trajan/internal/engine"
)

// GitLab exposes no single project-roster surface, so the roster is rebuilt from the
// one-file-per-project detail collect wrote.
type projectMeta struct {
	FullPath      string
	ID            int64
	DefaultBranch string
}

// Entity records must land before the job records, which must land before the
// correlation joins, because each stage reads back what the previous one wrote.
// Per-item failures accumulate in timer.Errors; only IO or a contract violation
// aborts the phase.
func Normalize(ctx context.Context, cfg *engine.Config, runDir string) error {
	rec, err := engine.RunPhase(ctx, runDir, engine.PhaseNormalize, engine.PhaseOptions{Script: "normalize"},
		func(ctx context.Context, env *engine.PhaseEnv) error {
			org := env.State().Org
			if org == "" {
				return fmt.Errorf("org not set in %s; run collect first", engine.RunMeta())
			}
			cfg.Sink().PhaseHeader("Normalize")

			timer := env.Timer()
			prior := engine.PriorPhase{RunDir: runDir}
			cp := env.Writer()
			projs, err := projects(prior)
			if err != nil {
				return err
			}

			normErr := normalizeEntities(ctx, prior, cp, org, projs, timer)
			if normErr == nil {
				_, normErr = normalizeJobs(ctx, prior, cp, org, projs, timer)
			}
			if normErr == nil {
				normErr = correlate(ctx, prior, cp, org, timer)
			}
			return normErr
		})
	if err != nil {
		return err
	}
	engine.PhaseDone(rec, cfg.Sink())
	return nil
}

// Normalize is sequential, so the timer needs no locking.
func emit(cp engine.CurrentPhase, timer *engine.PhaseTimer, rel string, rec any) error {
	if err := cp.Write(rel, rec); err != nil {
		return err
	}
	timer.OutputFiles++
	return nil
}

func itemErr(timer *engine.PhaseTimer, subject string, err error) {
	timer.Errors = append(timer.Errors, fmt.Sprintf("%s: %v", subject, err))
}

// Directory iteration order is stable, so re-runs produce identical output.
func projects(prior engine.PriorPhase) ([]projectMeta, error) {
	files, err := prior.IterJSON(engine.DirCollect + "/project")
	if err != nil {
		return nil, err
	}
	out := make([]projectMeta, 0, len(files))
	for _, f := range files {
		var env map[string]any
		if err := json.Unmarshal(f.Data, &env); err != nil {
			continue
		}
		d := entMap(env["data"])
		fp := entStr(d["path_with_namespace"])
		if fp == "" || entUnobserved(d) {
			continue
		}
		out = append(out, projectMeta{
			FullPath:      fp,
			ID:            entInt64(d["id"]),
			DefaultBranch: entStr(d["default_branch"]),
		})
	}
	return out, nil
}
