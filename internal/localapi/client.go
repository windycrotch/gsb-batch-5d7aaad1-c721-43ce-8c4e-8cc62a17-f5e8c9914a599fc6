package localapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"imece/internal/identity"
	"imece/internal/node"
	"imece/internal/queue"
)

// APIError is an error answer of the local API.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("%s (HTTP %d)", e.Msg, e.Status) }

// ErrNotRunning is returned when the node's local API cannot be reached.
var ErrNotRunning = errors.New("the imece node is not running (start it with `imece node`, or with `imece app`)")

// Client talks to a node's local API.
type Client struct {
	info Info
	path string // when set, local.json is read again before every request
	http *http.Client
}

// NewClient reads local.json at path.
func NewClient(path string) (*Client, error) {
	info, err := ReadInfo(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	return NewClientFor(info), nil
}

// NewClientAt builds a client that reads local.json at path before every
// request, so it works whether or not the node runs yet, and follows the node
// to its new port and token when it is restarted. A request while no node runs
// fails with ErrNotRunning.
func NewClientAt(path string) *Client { return &Client{path: path, http: &http.Client{}} }

// NewClientFor builds a client from known connection details.
func NewClientFor(info Info) *Client { return &Client{info: info, http: &http.Client{}} }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ctype := "application/json"
	if data, ok := in.([]byte); ok { // bytes to store, not JSON
		body, ctype = bytes.NewReader(data), "application/octet-stream"
	} else if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	info := c.info
	if c.path != "" {
		var err error
		if info, err = ReadInfo(c.path); err != nil {
			return fmt.Errorf("%w: %v", ErrNotRunning, err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+info.Addr+Prefix+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	if in != nil {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(raw))
		}
		return &APIError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	if f, ok := out.(*OutputFile); ok {
		f.Body, f.Type = raw, resp.Header.Get("Content-Type")
		return nil
	}
	return json.Unmarshal(raw, out)
}

func get[T any](c *Client, ctx context.Context, path string) (T, error) {
	var out T
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func post[T any](c *Client, ctx context.Context, path string, in any) (T, error) {
	var out T
	err := c.do(ctx, http.MethodPost, path, in, &out)
	return out, err
}

func esc(s string) string { return url.PathEscape(s) }

func jobPath(owner identity.PublicKey, task, verb string) string {
	return "/jobs/" + esc(string(owner)) + "/" + esc(task) + "/" + verb
}

// Status describes the node.
func (c *Client) Status(ctx context.Context) (Status, error) { return get[Status](c, ctx, "/status") }

// Peers lists the members the node knows.
func (c *Client) Peers(ctx context.Context) ([]node.Peer, error) {
	return get[[]node.Peer](c, ctx, "/peers")
}

// Tasks lists the node's own tasks, newest first, optionally only those in
// the given statuses.
func (c *Client) Tasks(ctx context.Context, statuses ...string) ([]queue.Task, error) {
	path := "/tasks"
	if len(statuses) > 0 {
		path += "?status=" + url.QueryEscape(strings.Join(statuses, ","))
	}
	return get[[]queue.Task](c, ctx, path)
}

// Task returns one of the node's own tasks.
func (c *Client) Task(ctx context.Context, id string) (queue.Task, error) {
	return get[queue.Task](c, ctx, "/tasks/"+esc(id))
}

// Post adds a task to the node's queue.
func (c *Client) Post(ctx context.Context, t NewTask) (queue.Task, error) {
	return post[queue.Task](c, ctx, "/tasks", t)
}

// Accept accepts a submitted result and returns the signed receipt.
func (c *Client) Accept(ctx context.Context, id string) (identity.Envelope, error) {
	r, err := post[ReceiptResponse](c, ctx, "/tasks/"+esc(id)+"/accept", nil)
	return r.Receipt, err
}

// Reject sends a submitted task back to the queue with a reason.
func (c *Client) Reject(ctx context.Context, id, reason string) error {
	return c.do(ctx, http.MethodPost, "/tasks/"+esc(id)+"/reject", ReasonRequest{Reason: reason}, nil)
}

// Reopen reopens a blocked or cancelled task, optionally replacing its text.
func (c *Client) Reopen(ctx context.Context, id string, body *string) error {
	return c.do(ctx, http.MethodPost, "/tasks/"+esc(id)+"/reopen", ReopenRequest{Body: body}, nil)
}

// Cancel withdraws a task.
func (c *Client) Cancel(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/tasks/"+esc(id)+"/cancel", nil, nil)
}

// Stale lists results kept aside, for one task or ("") all.
func (c *Client) Stale(ctx context.Context, taskID string) ([]queue.StaleResult, error) {
	return get[[]queue.StaleResult](c, ctx, "/stale?task="+url.QueryEscape(taskID))
}

// Adopt makes a kept-aside result the task's submission.
func (c *Client) Adopt(ctx context.Context, staleID int64) error {
	return c.do(ctx, http.MethodPost, "/stale/"+strconv.FormatInt(staleID, 10)+"/adopt", nil, nil)
}

// Jobs lists the tasks this node took.
func (c *Client) Jobs(ctx context.Context) ([]node.Job, error) {
	return get[[]node.Job](c, ctx, "/jobs")
}

// Next waits up to waitSeconds for work; the job is nil when none came.
func (c *Client) Next(ctx context.Context, tags []string, waitSeconds int) (*node.Job, error) {
	r, err := post[NextResponse](c, ctx, "/next", NextRequest{Tags: tags, WaitSeconds: waitSeconds})
	return r.Job, err
}

// Heartbeat renews the lease of a job and returns the new lease end.
func (c *Client) Heartbeat(ctx context.Context, owner identity.PublicKey, task, note string) (int64, error) {
	r, err := post[map[string]int64](c, ctx, jobPath(owner, task, "heartbeat"), NoteRequest{Note: note})
	return r["lease_until"], err
}

// Submit hands in the result of a job.
func (c *Client) Submit(ctx context.Context, owner identity.PublicKey, task string, res node.Result) (*node.Job, error) {
	return c.SubmitWith(ctx, owner, task, SubmitRequest{Result: res})
}

// Block hands a job back with a question.
func (c *Client) Block(ctx context.Context, owner identity.PublicKey, task, question string) error {
	return c.do(ctx, http.MethodPost, jobPath(owner, task, "block"), QuestionRequest{Question: question}, nil)
}

// Release hands a job back unfinished, with the reason.
func (c *Client) Release(ctx context.Context, owner identity.PublicKey, task, reason string) error {
	return c.do(ctx, http.MethodPost, jobPath(owner, task, "release"), ReleaseRequest{Reason: reason}, nil)
}

// Subtask cuts a subtask from a running job and posts it in this node's queue.
func (c *Client) Subtask(ctx context.Context, owner identity.PublicKey, task string, t NewTask) (queue.Task, error) {
	return post[queue.Task](c, ctx, jobPath(owner, task, "subtasks"), t)
}

// Receipts lists the receipts the node holds.
func (c *Client) Receipts(ctx context.Context) ([]node.ReceiptRow, error) {
	return get[[]node.ReceiptRow](c, ctx, "/receipts")
}

// ClearEvents marks every event so far as cleared and returns the ID of the
// last one.
func (c *Client) ClearEvents(ctx context.Context) (int64, error) {
	r, err := post[ClearResponse](c, ctx, "/events/clear", nil)
	return r.Through, err
}

// Events lists events with an ID above after, oldest first.
func (c *Client) Events(ctx context.Context, after int64, limit int) ([]node.Event, error) {
	return get[[]node.Event](c, ctx, fmt.Sprintf("/events?after=%d&limit=%d", after, limit))
}
