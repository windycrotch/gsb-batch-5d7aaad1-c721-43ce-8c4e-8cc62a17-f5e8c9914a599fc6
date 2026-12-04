package main

import (
	"context"
	"fmt"
	"strings"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
)

// multi is a flag that may be given more than once.
type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

// parseFile reads path[:name]. The name is what follows the last colon when
// it is a valid file name, so a Windows drive letter is not mistaken for one.
func parseFile(spec string) localapi.FileArg {
	if i := strings.LastIndex(spec, ":"); i > 0 && blob.ValidName(spec[i+1:]) == nil {
		return localapi.FileArg{Path: spec[:i], Name: spec[i+1:]}
	}
	return localapi.FileArg{Path: spec}
}

func parseFiles(specs []string) []localapi.FileArg {
	var out []localapi.FileArg
	for _, s := range specs {
		out = append(out, parseFile(s))
	}
	return out
}

func cmdPost(ctx context.Context, e env, args []string) error {
	var body, bodyFile, tags, after, scope, repo, base string
	var priority, size int
	var id string
	var sub bool
	var files, paths multi
	return remote(ctx, e, "post", args, [2]int{1, 1}, func(c *cli) {
		c.StringVar(&body, "body", "", "task text")
		c.StringVar(&bodyFile, "body-file", "", "read the task text from a file (- for stdin)")
		c.StringVar(&tags, "tags", "", "comma-separated tags")
		c.StringVar(&after, "after", "", "comma-separated IDs that must be accepted first")
		c.StringVar(&scope, "scope", "", "files, snapshot or full (with --repo: default snapshot)")
		c.StringVar(&id, "id", "", "task ID (letters, digits, . _ -; default: a random one)")
		c.IntVar(&priority, "priority", 0, "higher goes first")
		c.IntVar(&size, "size", 0, "estimated effort")
		c.BoolVar(&sub, "allow-subtasks", false, "let the worker cut the task into subtasks")
		c.Var(&files, "file", "add a local file as an input, path[:name] (repeatable)")
		c.StringVar(&repo, "repo", "", "send this git repository (see --scope)")
		c.StringVar(&base, "base", "", "with --repo: the commit or ref to send (default HEAD)")
		c.Var(&paths, "path", "with --repo: send only this path (repeatable; required for scope files)")
	}, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		text, err := readBody(e, body, bodyFile)
		if err != nil {
			return nil, nil, err
		}
		if repo == "" && (base != "" || len(paths) > 0) {
			return nil, nil, usagef("--base and --path need --repo")
		}
		req := localapi.PostRequest{
			NewTask: localapi.NewTask{
				TaskSpec: proto.TaskSpec{ID: id, Title: c.args[0], Body: text, Tags: splitList(tags), Scope: scope, Size: size, AllowSubtasks: sub},
				Deps:     splitList(after), Priority: priority,
			},
			Files: parseFiles(files),
		}
		if repo != "" {
			req.Repo = &localapi.RepoArg{Dir: repo, Base: base, Scope: scope, Paths: paths}
		}
		t, err := api.PostWith(ctx, req)
		return t, say("Posted task %s.", t.ID), err
	})
}

func cmdOutputs(ctx context.Context, e env, args []string) error {
	var to string
	return remote(ctx, e, "outputs", args, [2]int{1, 1}, func(c *cli) {
		c.StringVar(&to, "to", "", "directory to write the files into (required)")
	}, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		if to == "" {
			return nil, nil, usagef("--to is required")
		}
		files, err := api.Export(ctx, c.args[0], to)
		return files, func(e env) {
			for _, f := range files {
				fmt.Fprintln(e.stdout, f)
			}
		}, err
	})
}

func cmdFetch(ctx context.Context, e env, args []string) error {
	var repo string
	return remote(ctx, e, "fetch", args, [2]int{1, 1}, func(c *cli) {
		c.StringVar(&repo, "repo", "", "your repository (required)")
	}, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		if repo == "" {
			return nil, nil, usagef("--repo is required")
		}
		got, err := api.Fetch(ctx, c.args[0], repo)
		return got, func(e env) {
			fmt.Fprintln(e.stdout, got.Ref)
			// stdout is the ref alone, for scripts; the rest is for people.
			if got.Replayed {
				fmt.Fprintf(e.stderr, "The worker's commits were rebuilt on your commit (new hashes); as they came: %s\n", got.Original)
			}
			if got.Note != "" {
				fmt.Fprintln(e.stderr, "Note: "+got.Note)
			}
		}, err
	})
}

func cmdInputs(ctx context.Context, e env, args []string) error {
	return remote(ctx, e, "inputs", args, [2]int{2, 2}, nil, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		in, err := api.Inputs(ctx, identity.PublicKey(c.args[0]), c.args[1])
		return in, func(e env) {
			fmt.Fprintln(e.stdout, in.InputsDir)
			if in.RepoDir != "" {
				fmt.Fprintf(e.stdout, "repo %s\nbase %s\n", in.RepoDir, in.Base)
			}
		}, err
	})
}

func cmdSubmit(ctx context.Context, e env, args []string) error {
	var summary, repo, base string
	var seconds, tokens int64
	var files multi
	return remote(ctx, e, "submit", args, [2]int{2, 2}, func(c *cli) {
		c.StringVar(&summary, "summary", "", "what you did (required)")
		c.Var(&files, "file", "upload a local file as an output, path[:name] (repeatable)")
		c.StringVar(&repo, "repo", "", "your work repository: its commits since the base are the result")
		c.StringVar(&base, "base", "", "with --repo: the base commit (default: the one the task names)")
		c.Int64Var(&seconds, "seconds", 0, "seconds you worked")
		c.Int64Var(&tokens, "tokens", 0, "tokens you used")
	}, func(ctx context.Context, c *cli, api *localapi.Client) (any, func(env), error) {
		if summary == "" {
			return nil, nil, usagef("--summary is required")
		}
		if repo == "" && base != "" {
			return nil, nil, usagef("--base needs --repo")
		}
		req := localapi.SubmitRequest{
			Result: node.Result{Summary: summary, Effort: proto.Effort{Seconds: seconds, Tokens: tokens}},
			Files:  parseFiles(files),
		}
		if repo != "" {
			req.Repo = &localapi.WorkRepo{Dir: repo, Base: base}
		}
		job, err := api.SubmitWith(ctx, identity.PublicKey(c.args[0]), c.args[1], req)
		if err != nil {
			return nil, nil, err
		}
		return job, say("Result of %s handed in (%s).", c.args[1], job.Status), nil
	})
}
