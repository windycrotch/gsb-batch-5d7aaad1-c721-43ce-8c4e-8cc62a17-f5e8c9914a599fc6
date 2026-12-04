package localapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"imece/internal/identity"
	"imece/internal/queue"
)

func (s *Server) next(ctx context.Context, _ *http.Request, in NextRequest) (NextResponse, error) {
	wait := min(max(in.WaitSeconds, 0), MaxWaitSeconds)
	// ctx is the request's: a caller that went away takes nothing.
	job, err := s.node.Next(ctx, in.Tags, time.Duration(wait)*time.Second)
	return NextResponse{Job: job}, err
}

// held reads the owner key and task id of a job route.
func held(r *http.Request) (identity.PublicKey, string, error) {
	owner := identity.PublicKey(r.PathValue("owner"))
	if _, err := owner.Bytes(); err != nil {
		return "", "", badRequest{err}
	}
	return owner, r.PathValue("task"), nil
}

func (s *Server) heartbeat(ctx context.Context, r *http.Request, in NoteRequest) (map[string]int64, error) {
	owner, task, err := held(r)
	if err != nil {
		return nil, err
	}
	lease, err := s.node.Heartbeat(ctx, owner, task, in.Note)
	return map[string]int64{"lease_until": lease}, err
}

func (s *Server) block(ctx context.Context, r *http.Request, in QuestionRequest) (empty, error) {
	owner, task, err := held(r)
	if err != nil {
		return empty{}, err
	}
	return empty{}, s.node.Block(ctx, owner, task, in.Question)
}

func (s *Server) release(ctx context.Context, r *http.Request, in ReleaseRequest) (empty, error) {
	owner, task, err := held(r)
	if err != nil {
		return empty{}, err
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return empty{}, badRequest{errors.New("a release needs a reason: the owner and the next worker read it")}
	}
	return empty{}, s.node.Release(ctx, owner, task, reason)
}

func (s *Server) subtask(_ context.Context, r *http.Request, in queue.NewTask) (queue.Task, error) {
	owner, task, err := held(r)
	if err != nil {
		return queue.Task{}, err
	}
	return s.node.PostSub(owner, task, in)
}
