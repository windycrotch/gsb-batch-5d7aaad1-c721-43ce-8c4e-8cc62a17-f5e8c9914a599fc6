package localapi_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/testnet"
)

func rawGet(t *testing.T, info localapi.Info, path, token, host string) int {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+info.Addr+localapi.Prefix+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAuthAndHostGuard(t *testing.T) {
	nw := testnet.New(t)
	info, err := localapi.ReadInfo(filepath.Join(nw.Founder.Dir, localapi.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(info.Addr, "127.0.0.1:") || len(info.Token) < 32 {
		t.Fatalf("info: %+v", info)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(filepath.Join(nw.Founder.Dir, localapi.FileName))
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("local.json mode %v", st.Mode())
		}
	}
	cases := []struct {
		name, token, host string
		want              int
	}{
		{"no token", "", "", 401},
		{"wrong token", info.Token + "x", "", 401},
		{"right token", info.Token, "", 200},
		{"localhost host", info.Token, "localhost:" + info.Addr[strings.LastIndex(info.Addr, ":")+1:], 200},
		{"rebound host", info.Token, "evil.example:80", 403},
		{"rebound host without token", "", "evil.example:80", 403},
	}
	for _, c := range cases {
		if got := rawGet(t, info, "/status", c.token, c.host); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestClientRoundTrip(t *testing.T) {
	nw := testnet.New(t)
	owner := nw.Founder
	worker := nw.Join("worker", owner)
	ctx := context.Background()

	st, err := owner.Client.Status(ctx)
	if err != nil || st.Network != nw.Secret.NetworkID() || st.Name != "founder" || st.Key != owner.Key() || st.Counts.Peers != 1 || st.Connected != 1 {
		t.Fatalf("status: %+v %v", st, err)
	}
	if _, err := owner.Client.Post(ctx, localapi.NewTask{}); !isStatus(err, 400) {
		t.Fatalf("a post without a title: %v", err)
	}
	if _, err := owner.Client.Task(ctx, "nope"); !isStatus(err, 404) {
		t.Fatalf("unknown task: %v", err)
	}
	task, err := owner.Client.Post(ctx, localapi.NewTask{TaskSpec: specOf("write it", "the body")})
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil || job.Grant.Task.ID != task.ID {
		t.Fatalf("next: %+v %v", job, err)
	}
	if _, err := worker.Client.Heartbeat(ctx, job.Owner, task.ID, "going"); err != nil {
		t.Fatal(err)
	}
	if got, _ := owner.Client.Task(ctx, task.ID); got.Note != "going" {
		t.Fatalf("note: %+v", got)
	}
	if _, err := worker.Client.Heartbeat(ctx, job.Owner, "unknown", ""); !isStatus(err, 404) {
		t.Fatalf("heartbeat on no job: %v", err)
	}
	if _, err := worker.Client.Submit(ctx, job.Owner, task.ID, node.Result{Summary: "done"}); err != nil {
		t.Fatal(err)
	}
	waiting, err := owner.Client.Tasks(ctx, queue.Submitted)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("submitted: %+v %v", waiting, err)
	}
	if err := owner.Client.Reject(ctx, task.ID, "try again"); err != nil {
		t.Fatal(err)
	}
	if err := owner.Client.Reject(ctx, task.ID, "again"); !isStatus(err, 409) {
		t.Fatalf("second reject: %v", err)
	}
	stale, err := owner.Client.Stale(ctx, "")
	if err != nil || len(stale) != 1 {
		t.Fatalf("stale: %+v %v", stale, err)
	}
	if err := owner.Client.Adopt(ctx, stale[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Client.Accept(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if rs, err := owner.Client.Receipts(ctx); err != nil || len(rs) != 1 {
		t.Fatalf("receipts: %+v %v", rs, err)
	}
	evs, err := owner.Client.Events(ctx, 0, 100)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events: %+v %v", evs, err)
	}
	if jobs, err := worker.Client.Jobs(ctx); err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %+v %v", jobs, err)
	}
	if err := owner.Client.Cancel(ctx, task.ID); !isStatus(err, 409) {
		t.Fatalf("cancel an accepted task: %v", err)
	}
}

func TestPeers(t *testing.T) {
	nw := testnet.New(t)
	w := nw.Join("w", nw.Founder)
	peers, err := w.Client.Peers(context.Background())
	if err != nil || len(peers) != 1 || peers[0].Name != "founder" {
		t.Fatalf("peers: %+v %v", peers, err)
	}
}

func TestNextWaitsForAPost(t *testing.T) {
	nw := testnet.New(t)
	owner := nw.Founder
	worker := nw.Join("worker", owner)
	ctx := context.Background()
	if job, err := worker.Client.Next(ctx, nil, 0); err != nil || job != nil {
		t.Fatalf("an empty queue: %+v %v", job, err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = owner.Client.Post(ctx, localapi.NewTask{TaskSpec: specOf("late", "")})
	}()
	start := time.Now()
	job, err := worker.Client.Next(ctx, nil, 30)
	if err != nil || job == nil || job.Grant.Task.Title != "late" {
		t.Fatalf("next: %+v %v", job, err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the long poll took %v", time.Since(start))
	}
}

func TestNextByADisconnectedCallerTakesNothing(t *testing.T) {
	nw := testnet.New(t)
	owner := nw.Founder
	worker := nw.Join("worker", owner)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := worker.Client.Next(ctx, nil, 30); errc <- err }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled next: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := owner.Client.Post(context.Background(), localapi.NewTask{TaskSpec: specOf("t", "")}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // longer than the node's polling pace
	tasks, _ := owner.Client.Tasks(context.Background(), queue.Running)
	if len(tasks) != 0 {
		t.Fatalf("a caller that left took a task: %+v", tasks)
	}
}

func TestSubtaskRoute(t *testing.T) {
	nw := testnet.New(t)
	owner := nw.Founder
	worker := nw.Join("worker", owner)
	ctx := context.Background()
	spec := specOf("parent", "")
	spec.AllowSubtasks = true
	task, _ := owner.Client.Post(ctx, localapi.NewTask{TaskSpec: spec})
	job, err := worker.Client.Next(ctx, nil, 5)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	sub, err := worker.Client.Subtask(ctx, job.Owner, task.ID, localapi.NewTask{TaskSpec: specOf("child", "")})
	if err != nil || sub.Depth != 1 || sub.Parent == nil || sub.Parent.TaskID != task.ID {
		t.Fatalf("subtask: %+v %v", sub, err)
	}
}

func isStatus(err error, status int) bool {
	var api *localapi.APIError
	return errors.As(err, &api) && api.Status == status
}

func specOf(title, body string) proto.TaskSpec { return proto.TaskSpec{Title: title, Body: body} }
