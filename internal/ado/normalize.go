package ado

import (
	"context"
	"fmt"
	"strings"

	"github.com/praetorian-inc/trajan/internal/engine"
)

type projectMeta struct {
	ID   string
	Name string
}

func Normalize(ctx context.Context, cfg *engine.Config, runDir string) error {
	rec, err := engine.RunPhase(ctx, runDir, engine.PhaseNormalize, engine.PhaseOptions{Script: "normalize"},
		func(ctx context.Context, env *engine.PhaseEnv) error {
			state := env.State()
			org := state.Org
			if org == "" {
				return fmt.Errorf("org not set in %s; run collect first", engine.RunMeta())
			}
			scope, err := ParseScope(state.Scope)
			if err != nil {
				return fmt.Errorf("scope %q in %s: %w", state.Scope, engine.RunMeta(), err)
			}

			timer := env.Timer()
			prior := engine.PriorPhase{RunDir: runDir}
			cp := env.Writer()

			normErr := normalizeEntities(ctx, prior, cp, org, scope.Project, timer)
			if normErr == nil {
				normErr = normalizePipelines(ctx, prior, cp, timer)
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

// The key already discriminates one edge of a kind from every other, so it is an
// identity and not just a filename.
func emitEdge(cp engine.CurrentPhase, timer *engine.PhaseTimer, kind, key string, rec map[string]any) error {
	rec["_id"] = key
	return emit(cp, timer, engine.NormalizeADOEdges(kind, key), rec)
}

// collect writes the whole org roster but fans out only to the scoped project, so a
// scoped run must re-apply that filter or it emits project subjects whose detail was
// never collected.
func projects(prior engine.PriorPhase, org, only string) []projectMeta {
	var out []projectMeta
	for _, raw := range entLoadList(prior, engine.CollectADOProjects(org)) {
		m := entMap(raw)
		id, name := entStr(m["id"]), entStr(m["name"])
		if id == "" || name == "" {
			continue
		}
		if only != "" && !strings.EqualFold(name, only) {
			continue
		}
		out = append(out, projectMeta{ID: id, Name: name})
	}
	return out
}
