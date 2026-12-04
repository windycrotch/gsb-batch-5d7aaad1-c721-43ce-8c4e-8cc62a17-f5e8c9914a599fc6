package localapi

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"

	"imece/internal/identity"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
)

// The node does not share the caller's working directory, so every path the
// client sends is made absolute first.

func absPaths(files []FileArg) ([]FileArg, error) {
	out := make([]FileArg, len(files))
	for i, f := range files {
		p, err := filepath.Abs(f.Path)
		if err != nil {
			return nil, err
		}
		out[i] = FileArg{Path: p, Name: f.Name}
	}
	return out, nil
}

// PostWith adds a task whose inputs are made from local files and a
// repository (see PostRequest).
func (c *Client) PostWith(ctx context.Context, req PostRequest) (queue.Task, error) {
	var err error
	if req.Files, err = absPaths(req.Files); err != nil {
		return queue.Task{}, err
	}
	if req.Repo != nil {
		r := *req.Repo
		if r.Dir != "" {
			if r.Dir, err = filepath.Abs(r.Dir); err != nil {
				return queue.Task{}, err
			}
		}
		req.Repo = &r
	}
	return post[queue.Task](c, ctx, "/tasks", req)
}

// AddInput stores a local file on the node and returns the reference to list
// in a task's inputs.
func (c *Client) AddInput(ctx context.Context, f FileArg) (proto.BlobRef, error) {
	fs, err := absPaths([]FileArg{f})
	if err != nil {
		return proto.BlobRef{}, err
	}
	return post[proto.BlobRef](c, ctx, "/inputs", fs[0])
}

// Export writes the outputs of a task's result into dir and returns the paths.
func (c *Client) Export(ctx context.Context, id, dir string) ([]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	r, err := post[ExportResponse](c, ctx, "/tasks/"+esc(id)+"/export", DirRequest{Dir: dir})
	return r.Files, err
}

// Upload stores data as an input named name, as the dashboard does with a
// file the user picks.
func (c *Client) Upload(ctx context.Context, name string, data []byte) (proto.BlobRef, error) {
	var ref proto.BlobRef
	err := c.do(ctx, http.MethodPost, "/inputs/upload?name="+url.QueryEscape(name), data, &ref)
	return ref, err
}

// OutputFile is one output file of a result, as the node sends it: its bytes
// and the type it is shown with.
type OutputFile struct {
	Body []byte
	Type string
}

// Output reads one output file of a task's current result.
func (c *Client) Output(ctx context.Context, id, name string) (OutputFile, error) {
	var f OutputFile
	err := c.do(ctx, http.MethodGet, "/tasks/"+esc(id)+"/output?name="+url.QueryEscape(name), nil, &f)
	return f, err
}

// Fetch brings a task's code result into the repository and says where it went.
func (c *Client) Fetch(ctx context.Context, id, repo string) (FetchResponse, error) {
	repo, err := filepath.Abs(repo)
	if err != nil {
		return FetchResponse{}, err
	}
	return post[FetchResponse](c, ctx, "/tasks/"+esc(id)+"/fetch", FetchRequest{Repo: repo})
}

// Inputs downloads a job's inputs and unpacks its repository, if any.
func (c *Client) Inputs(ctx context.Context, owner identity.PublicKey, task string) (InputsResponse, error) {
	return post[InputsResponse](c, ctx, jobPath(owner, task, "inputs"), nil)
}

// Commit commits the changes in a running job's repository clone.
func (c *Client) Commit(ctx context.Context, owner identity.PublicKey, task, message string) (CommitResponse, error) {
	return c.CommitWith(ctx, owner, task, CommitRequest{Message: message})
}

// CommitWith is Commit with the options of CommitRequest.
func (c *Client) CommitWith(ctx context.Context, owner identity.PublicKey, task string, req CommitRequest) (CommitResponse, error) {
	return post[CommitResponse](c, ctx, jobPath(owner, task, "commit"), req)
}

// SubmitWith hands in a result together with local files and the worker's
// repository (see SubmitRequest).
func (c *Client) SubmitWith(ctx context.Context, owner identity.PublicKey, task string, req SubmitRequest) (*node.Job, error) {
	var err error
	if req.Files, err = absPaths(req.Files); err != nil {
		return nil, err
	}
	if req.Repo != nil {
		r := *req.Repo
		if r.Dir, err = filepath.Abs(r.Dir); err != nil {
			return nil, err
		}
		req.Repo = &r
	}
	r, err := post[JobResponse](c, ctx, jobPath(owner, task, "submit"), req)
	return r.Job, err
}
