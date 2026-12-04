package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"imece/internal/node"
	"imece/internal/queue"
)

// call is the shape of every handler: a decoded body in, a value out.
type call[In, Out any] func(ctx context.Context, r *http.Request, in In) (Out, error)

// route adapts a typed call to an http.HandlerFunc. An empty body decodes to
// the zero In; a nil-valued Out is sent as {}.
func route[In, Out any](f call[In, Out]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in In
		if r.Body != nil && r.ContentLength != 0 {
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			if len(strings.TrimSpace(string(raw))) > 0 {
				if err := json.Unmarshal(raw, &in); err != nil {
					writeError(w, http.StatusBadRequest, "bad JSON body: "+err.Error())
					return
				}
			}
		}
		out, err := f(r.Context(), r, in)
		if err != nil {
			writeError(w, statusOf(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

type empty struct{}

// handler serves the API under Prefix, which always needs the token. Nothing
// else is served: the web page is the launcher's.
func (s *Server) handler() http.Handler {
	top := http.NewServeMux()
	top.Handle(Prefix+"/", s.tokenGuard(s.api()))
	top.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "no such endpoint") })
	return s.hostGuard(top)
}

func (s *Server) api() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, h) }
	p := Prefix
	handle("GET "+p+"/status", route(s.status))
	handle("GET "+p+"/peers", route(s.peers))
	handle("GET "+p+"/tasks", route(s.tasks))
	handle("POST "+p+"/tasks", route(s.post))
	handle("GET "+p+"/tasks/{id}", route(s.task))
	handle("POST "+p+"/tasks/{id}/accept", route(s.accept))
	handle("POST "+p+"/tasks/{id}/reject", route(s.reject))
	handle("POST "+p+"/tasks/{id}/reopen", route(s.reopen))
	handle("POST "+p+"/tasks/{id}/cancel", route(s.cancel))
	handle("GET "+p+"/stale", route(s.stale))
	handle("POST "+p+"/stale/{id}/adopt", route(s.adopt))
	handle("GET "+p+"/jobs", route(s.jobs))
	handle("POST "+p+"/next", route(s.next))
	handle("POST "+p+"/jobs/{owner}/{task}/heartbeat", route(s.heartbeat))
	handle("POST "+p+"/jobs/{owner}/{task}/commit", route(s.commit))
	handle("POST "+p+"/jobs/{owner}/{task}/submit", route(s.submit))
	handle("POST "+p+"/jobs/{owner}/{task}/block", route(s.block))
	handle("POST "+p+"/jobs/{owner}/{task}/release", route(s.release))
	handle("POST "+p+"/jobs/{owner}/{task}/subtasks", route(s.subtask))
	handle("GET "+p+"/receipts", route(s.receipts))
	handle("GET "+p+"/events", route(s.events))
	handle("POST "+p+"/events/clear", route(s.clearEvents))
	handle("GET "+p+"/stream", s.stream)
	s.fileRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "no such endpoint") })
	return mux
}

func (s *Server) status(_ context.Context, _ *http.Request, _ empty) (Status, error) {
	n := s.node
	c := Counts{Tasks: map[string]int{}, Jobs: map[string]int{}}
	tasks, err := n.Queue.List()
	if err != nil {
		return Status{}, err
	}
	for _, t := range tasks {
		c.Tasks[t.Status]++
	}
	jobs, err := n.Jobs()
	if err != nil {
		return Status{}, err
	}
	for _, j := range jobs {
		c.Jobs[j.Status]++
	}
	peers, err := n.Peers()
	if err != nil {
		return Status{}, err
	}
	c.Peers = len(peers)
	connected := 0
	for _, p := range peers {
		if p.Conn == node.ConnDirect {
			connected++
		}
	}
	cleared, err := n.EventsCleared()
	if err != nil {
		return Status{}, err
	}
	return Status{
		Key: n.Key(), Fingerprint: n.Key().Short(), Name: n.Name(), Network: n.Network(),
		Connected: connected, Counts: c, EventsCleared: cleared,
	}, nil
}

func (s *Server) peers(_ context.Context, _ *http.Request, _ empty) ([]PeerView, error) {
	ps, err := s.node.Peers()
	out := make([]PeerView, len(ps))
	for i, p := range ps {
		out[i] = PeerView{Peer: p, Fingerprint: p.NodeKey.Short()}
	}
	return out, err
}

func (s *Server) tasks(_ context.Context, r *http.Request, _ empty) ([]queue.Task, error) {
	all, err := s.node.Queue.List()
	want := r.URL.Query().Get("status")
	if err != nil || want == "" {
		return all, err
	}
	keep := map[string]bool{}
	for _, st := range strings.Split(want, ",") {
		keep[st] = true
	}
	out := []queue.Task{}
	for _, t := range all {
		if keep[t.Status] {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *Server) task(_ context.Context, r *http.Request, _ empty) (queue.Task, error) {
	return s.node.Queue.Get(r.PathValue("id"))
}

func (s *Server) accept(_ context.Context, r *http.Request, _ empty) (ReceiptResponse, error) {
	env, err := s.node.Accept(r.PathValue("id"))
	return ReceiptResponse{Receipt: env}, err
}

func (s *Server) reject(_ context.Context, r *http.Request, in ReasonRequest) (empty, error) {
	return empty{}, s.node.Reject(r.PathValue("id"), in.Reason)
}

func (s *Server) reopen(_ context.Context, r *http.Request, in ReopenRequest) (empty, error) {
	id := r.PathValue("id")
	if in.Body != nil {
		// A new text must not lose the line that names a code task's base.
		if t, err := s.node.Queue.Get(id); err == nil {
			body := keepBase(t.Body, keepReport(t.Body, *in.Body))
			in.Body = &body
		}
	}
	return empty{}, s.node.Queue.Reopen(id, in.Body)
}

func (s *Server) cancel(_ context.Context, r *http.Request, _ empty) (empty, error) {
	return empty{}, s.node.Queue.Cancel(r.PathValue("id"))
}

func (s *Server) stale(_ context.Context, r *http.Request, _ empty) ([]queue.StaleResult, error) {
	return s.node.Queue.StaleResults(r.URL.Query().Get("task"))
}

func (s *Server) adopt(_ context.Context, r *http.Request, _ empty) (empty, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return empty{}, badRequest{errors.New("the stale result id must be a number")}
	}
	return empty{}, s.node.Queue.AdoptStale(id)
}

func (s *Server) jobs(_ context.Context, _ *http.Request, _ empty) ([]node.Job, error) {
	return s.node.Jobs()
}

func (s *Server) receipts(_ context.Context, _ *http.Request, _ empty) ([]node.ReceiptRow, error) {
	return s.node.Receipts()
}

func (s *Server) events(_ context.Context, r *http.Request, _ empty) ([]node.Event, error) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return s.node.Events(after, limit)
}

func (s *Server) clearEvents(_ context.Context, _ *http.Request, _ empty) (ClearResponse, error) {
	last, err := s.node.ClearEvents()
	return ClearResponse{Through: last}, err
}
