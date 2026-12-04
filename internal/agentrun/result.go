package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
)

// ResultFile is the file in the task's work directory where the agent says
// how the task ends. The agent needs no imece tool, so no MCP server: any
// coding agent that can write a file can do a task, and the schemas of the
// imece tools (about 7.7k tokens) are not sent on every turn. The runner
// reads the file when the agent has ended and hands the task back itself.
const ResultFile = "imece-result.json"

// result is the content of ResultFile.
type result struct {
	Action   string   `json:"action"` // submit, block or release
	Summary  string   `json:"summary"`
	Files    []string `json:"files"`
	Question string   `json:"question"`
	Reason   string   `json:"reason"`
}

// readResult reads the agent's result; nil, nil when there is none.
func readResult(workDir string) (*result, error) {
	raw, err := os.ReadFile(filepath.Join(workDir, ResultFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var res result
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return nil, fmt.Errorf("%s is not valid: %v", ResultFile, err)
	}
	res.Action = strings.TrimSpace(res.Action)
	switch res.Action {
	case "submit":
		if strings.TrimSpace(res.Summary) == "" {
			return nil, fmt.Errorf(`%s: a submit needs a "summary"`, ResultFile)
		}
	case "block":
		if strings.TrimSpace(res.Question) == "" {
			return nil, fmt.Errorf(`%s: a block needs a "question"`, ResultFile)
		}
	case "release":
		if strings.TrimSpace(res.Reason) == "" {
			return nil, fmt.Errorf(`%s: a release needs a "reason"`, ResultFile)
		}
	default:
		return nil, fmt.Errorf(`%s: "action" must be "submit", "block" or "release", not %q`, ResultFile, res.Action)
	}
	return &res, nil
}

// inside resolves p, a path in dir (relative to dir, or absolute), and
// refuses one that leads out of dir, also through a symbolic link: the
// agent sends files of the task, never another file of this machine.
func inside(dir, p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("output file %s: %v", p, err)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("output file %s is not in the work directory %s", p, dir)
	}
	if st, err := os.Stat(real); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("output file %s is not a file", p)
	}
	return real, nil
}

// handBack does what the agent's result says. A refused result (a missing
// file, a file outside the work directory) is an error that goes to the
// next run of the agent.
func handBack(ctx context.Context, api *localapi.Client, job node.Job, in localapi.InputsResponse, res *result, eff proto.Effort) (string, error) {
	owner, id := job.Owner, job.Grant.Task.ID
	switch res.Action {
	case "block":
		return "blocked with a question to the owner", api.Block(ctx, owner, id, strings.TrimSpace(res.Question))
	case "release":
		return "released", api.Release(ctx, owner, id, strings.TrimSpace(res.Reason))
	}
	req := localapi.SubmitRequest{Result: node.Result{Summary: strings.TrimSpace(res.Summary), Effort: eff}}
	seen := map[string]bool{}
	for _, f := range res.Files {
		if strings.TrimSpace(f) == "" {
			continue
		}
		path, err := inside(in.WorkDir, f)
		if err != nil {
			return "", err
		}
		name := filepath.ToSlash(f)
		if filepath.IsAbs(f) {
			if rel, err := filepath.Rel(in.WorkDir, f); err == nil {
				name = filepath.ToSlash(rel)
			} else {
				name = filepath.Base(f)
			}
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		req.Files = append(req.Files, localapi.FileArg{Path: path, Name: name})
	}
	if in.RepoDir != "" {
		// What the agent left uncommitted is part of its work. An agent that
		// made its own commits chose its files: imece then adds only the
		// changes to tracked files, and names the new files it left out, as
		// a tool of the machine (an import, a cache) often makes them.
		tracked := madeCommits(in.RepoDir, in.Base)
		c, err := api.CommitWith(ctx, owner, id, localapi.CommitRequest{Message: "imece: the work of task " + id, Tracked: tracked})
		if err != nil && !strings.Contains(err.Error(), "nothing to commit") {
			return "", fmt.Errorf("cannot commit the work in the clone: %v", err)
		}
		if note := leftOut(c.Left); note != "" {
			req.Result.Summary += note
		}
		if hasCommits(in.RepoDir, in.Base) {
			req.Repo = &localapi.WorkRepo{Dir: in.RepoDir}
		}
	}
	j, err := api.SubmitWith(ctx, owner, id, req)
	if err != nil {
		return "", err
	}
	if j != nil && j.Status == node.JobOutbox {
		return "submitted; the owner cannot be reached, so the result goes when it is back", nil
	}
	return "submitted; the owner decides", nil
}

// leftOutMax is how many left-out files the note names.
const leftOutMax = 20

// leftOut is the note for the owner about the new files that imece did not
// commit; empty when there are none.
func leftOut(files []string) string {
	if len(files) == 0 {
		return ""
	}
	shown := files[:min(len(files), leftOutMax)]
	more := ""
	if n := len(files) - len(shown); n > 0 {
		more = fmt.Sprintf(" and %d more", n)
	}
	return fmt.Sprintf("\n\n[imece] The agent made its own commits and left %d new file(s) that it did not commit. They are not in the result: %s%s.",
		len(files), strings.Join(shown, ", "), more)
}

// madeCommits tells whether the agent committed since base; false when that
// cannot be told, so imece commits every change, as before.
func madeCommits(repo, base string) bool {
	if base == "" {
		return false
	}
	out, err := exec.Command("git", "-C", repo, "rev-list", "--count", base+"..HEAD").Output()
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return err == nil && n > 0
}

// hasCommits tells whether the clone has commits since base; true when that
// cannot be told, so the node decides.
func hasCommits(repo, base string) bool {
	if base == "" {
		return true
	}
	out, err := exec.Command("git", "-C", repo, "rev-list", "--count", base+"..HEAD").Output()
	if err != nil {
		return true
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return err != nil || n > 0
}
