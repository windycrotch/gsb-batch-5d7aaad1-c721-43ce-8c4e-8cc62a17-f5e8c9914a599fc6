package node

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
	"imece/internal/queue"
	"imece/internal/store"
)

const lease = 10 * time.Minute

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// net3 is a test network: nodes on loopback that share one secret, all on
// one clock.
type net3 struct {
	t       *testing.T
	clock   *clock
	secret  p2p.Secret
	founder *live // the first node; v2 has no founder role
}

type live struct {
	*Node
	stop func()
}

func (nw *net3) opts() Options {
	return Options{Now: nw.clock.now, Lease: lease, Local: true, DirectWait: 5 * time.Second}
}

func newNetwork(t *testing.T) *net3 {
	t.Helper()
	nw := &net3{t: t, clock: &clock{t: time.Unix(1_800_000_000, 0)}}
	dir := filepath.Join(t.TempDir(), "founder")
	secret, err := Init(dir, Setup{Name: "founder"})
	if err != nil {
		t.Fatal(err)
	}
	nw.secret = secret
	nw.founder = nw.open(dir)
	return nw
}

func (nw *net3) open(dir string) *live {
	nw.t.Helper()
	n, err := Open(dir, nw.opts())
	if err != nil {
		nw.t.Fatal(err)
	}
	l := &live{Node: n}
	nw.t.Cleanup(func() { n.Close() }) // registered first: runs after the server stopped
	l.serve(nw.t)
	return l
}

// serve starts (or restarts) the node's peer API.
func (l *live) serve(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = l.Serve(ctx)
	}()
	l.stop = func() {
		cancel()
		<-done
	}
	t.Cleanup(func() { l.stop() })
}

// node makes a node with the given secret, not yet linked to anyone.
func (nw *net3) node(name string, secret p2p.Secret) *live {
	nw.t.Helper()
	dir := filepath.Join(nw.t.TempDir(), name)
	if err := Join(dir, Setup{Name: name}, secret); err != nil {
		nw.t.Fatal(err)
	}
	return nw.open(dir)
}

// join adds a member and links it with the first node and the others, as
// discovery would.
func (nw *net3) join(name string, others ...*live) *live {
	nw.t.Helper()
	l := nw.node(name, nw.secret)
	for _, o := range append([]*live{nw.founder}, others...) {
		if err := l.Reach(context.Background(), o.AddrInfo()); err != nil {
			nw.t.Fatal(err)
		}
	}
	return l
}

func next(t *testing.T, n *live) *Job {
	t.Helper()
	j, err := n.Next(context.Background(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func jobStatus(t *testing.T, n *live, taskID string) string {
	t.Helper()
	js, err := n.jobs(`task_id=?`, taskID)
	if err != nil || len(js) != 1 {
		t.Fatalf("job %s: %v %v", taskID, js, err)
	}
	return js[0].Status
}

func post(t *testing.T, n *live, spec proto.TaskSpec) queue.Task {
	t.Helper()
	task, err := n.Queue.Post(queue.NewTask{TaskSpec: spec})
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestWorkGoesRoundWithAReceiptOnBothSides(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	ctx := context.Background()
	post(t, owner, proto.TaskSpec{ID: "t1", Title: "write the report", Size: 2})

	j := next(t, worker)
	if j == nil || j.Owner != owner.Key() || j.Grant.Task.ID != "t1" {
		t.Fatalf("job: %+v", j)
	}
	if again := next(t, worker); again == nil || again.Grant.Task.ID != "t1" {
		t.Fatalf("a node that is doing a job must get that job, got %+v", again)
	}
	if _, err := worker.Heartbeat(ctx, owner.Key(), "t1", "halfway"); err != nil {
		t.Fatal(err)
	}
	if task, _ := owner.Queue.Get("t1"); task.Note != "halfway" || task.Status != queue.Running {
		t.Fatalf("owner's view while running: %+v", task)
	}
	done, err := worker.Submit(ctx, owner.Key(), "t1", Result{Summary: "report attached", Effort: proto.Effort{Seconds: 90, Tokens: 1200}})
	if err != nil || done.Status != JobDelivered {
		t.Fatalf("submit: %+v %v", done, err)
	}
	if _, err := owner.Queue.Accept("t1"); err != nil {
		t.Fatal(err)
	}
	nw.clock.add(time.Hour)
	worker.Flush(ctx)
	if got := jobStatus(t, worker, "t1"); got != JobAccepted {
		t.Fatalf("job after accept: %s", got)
	}
	mine, _ := owner.Receipts()
	theirs, _ := worker.Receipts()
	if len(mine) != 1 || len(theirs) != 1 || mine[0].Envelope != theirs[0].Envelope {
		t.Fatalf("receipts differ: %+v / %+v", mine, theirs)
	}
	r, s, err := proto.OpenReceipt(theirs[0].Envelope)
	if err != nil || s.WorkerKey != worker.Key() || s.Effort.Tokens != 1200 || r.Size != 2 {
		t.Fatalf("receipt: %+v %+v %v", r, s, err)
	}
}

func TestAGoneWorkersTaskIsRetakenAndItsLateResultKept(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	first := nw.join("first", owner)
	second := nw.join("second", owner, first)
	ctx := context.Background()
	post(t, owner, proto.TaskSpec{ID: "t1", Title: "one"})

	if j := next(t, first); j == nil {
		t.Fatal("first worker got no job")
	}
	if j := next(t, second); j != nil {
		t.Fatalf("a held task was handed out again: %+v", j)
	}
	nw.clock.add(lease + time.Minute)
	j2 := next(t, second)
	if j2 == nil || j2.Grant.Attempt != 2 {
		t.Fatalf("second worker after the lease ran out: %+v", j2)
	}
	late, err := first.Submit(ctx, owner.Key(), "t1", Result{Summary: "late"})
	if err != nil || late.Status != JobStale {
		t.Fatalf("late submit: %+v %v", late, err)
	}
	stale, _ := owner.Queue.StaleResults("t1")
	if task, _ := owner.Queue.Get("t1"); len(stale) != 1 || task.Status != queue.Running || task.ClaimedBy != second.Key() {
		t.Fatalf("owner after the late result: %+v, stale %+v", task, stale)
	}
	if _, err := first.Heartbeat(ctx, owner.Key(), "t1", ""); !errors.Is(err, ErrNoJob) {
		t.Fatalf("heartbeat of a finished job: %v", err)
	}
}

func TestAResultWaitsForAnOwnerThatIsAway(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	ctx := context.Background()
	post(t, owner, proto.TaskSpec{ID: "t1", Title: "one"})
	if j := next(t, worker); j == nil {
		t.Fatal("no job")
	}

	owner.stop()
	out, err := worker.Submit(ctx, owner.Key(), "t1", Result{Summary: "done while you were away"})
	if err != nil || out.Status != JobOutbox {
		t.Fatalf("submit to an owner that is away: %+v %v", out, err)
	}
	worker.Flush(ctx) // not due yet: nothing changes
	if got := jobStatus(t, worker, "t1"); got != JobOutbox {
		t.Fatalf("job while the owner is away: %s", got)
	}

	owner.serve(t)
	nw.clock.add(time.Minute)
	for range 2 { // a second delivery must change nothing
		worker.Flush(ctx)
		nw.clock.add(time.Hour)
	}
	if got := jobStatus(t, worker, "t1"); got != JobDelivered {
		t.Fatalf("job after the owner came back: %s", got)
	}
	stale, _ := owner.Queue.StaleResults("")
	if task, _ := owner.Queue.Get("t1"); task.Status != queue.Submitted || len(stale) != 0 {
		t.Fatalf("owner after delivery: %+v, stale %+v", task, stale)
	}
	if err := owner.Queue.Reject("t1", "too short"); err != nil {
		t.Fatal(err)
	}
	worker.Flush(ctx)
	js, _ := worker.jobs(`task_id='t1'`)
	if js[0].Status != JobRejected || js[0].Feedback != "too short" {
		t.Fatalf("job after reject: %+v", js[0])
	}
}

func TestOnlyHoldersOfTheSecretAreServed(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	ctx := context.Background()
	post(t, owner, proto.TaskSpec{ID: "t1", Title: "one"})

	other, _ := p2p.NewSecret()
	stranger := nw.node("stranger", other)
	if err := stranger.Reach(ctx, owner.AddrInfo()); !errors.Is(err, p2p.ErrNotMember) {
		t.Fatalf("a node with another secret: %v, want ErrNotMember", err)
	}
	if err := stranger.call(ctx, owner.Key(), http.MethodPost, "/v1/claim", proto.ClaimRequest{}, nil); err == nil {
		t.Fatal("a node with another secret was answered")
	}
	// One that skips the handshake and opens a peer API stream anyway gets it
	// reset before the request is read.
	hc := p2p.Client(stranger.net.Host, owner.net.Host.ID(), func(context.Context) error { return nil })
	if resp, err := hc.Post(p2p.BaseURL+"/v1/claim", "application/json", strings.NewReader(`{}`)); err == nil {
		resp.Body.Close()
		t.Fatalf("a stream that skipped the handshake was answered: %d", resp.StatusCode)
	}
	if j, err := stranger.Next(ctx, nil, 0); j != nil {
		t.Fatalf("a stranger got work: %+v %v", j, err)
	}
	peers, _ := owner.Peers()
	for _, p := range peers {
		if p.NodeKey == stranger.Key() {
			t.Fatal("the stranger was recorded as a member")
		}
	}
	if task, _ := owner.Queue.Get("t1"); task.Status != queue.Open {
		t.Fatalf("the task after refusals: %+v", task)
	}

	// Members learn each other's names from the member itself.
	got := map[identity.PublicKey]string{}
	for _, p := range peers {
		got[p.NodeKey] = p.Name
	}
	if got[nw.founder.Key()] != "founder" {
		t.Fatalf("the owner's view of the members: %+v", peers)
	}
}

func TestANewSecretForgetsTheMembers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "n")
	first, err := Init(dir, Setup{Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, secretFile))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 { // Windows has no Unix modes to check
		t.Fatalf("the secret file's mode: %v", info.Mode().Perm())
	}
	db, err := store.Open(filepath.Join(dir, dbFile))
	if err != nil {
		t.Fatal(err)
	}
	k, _ := identity.Generate()
	_, _ = db.Exec(`INSERT INTO peers (node_key, name) VALUES (?, 'old')`, k.Public())
	db.Close()
	next, _ := p2p.NewSecret()
	if err := SetSecret(dir, next); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecret(dir); err != nil || got != next || got == first {
		t.Fatalf("secret after the change: %v", err)
	}
	n, err := Open(dir, Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if ps, _ := n.Peers(); len(ps) != 0 {
		t.Fatalf("members of the old network kept: %+v", ps)
	}
	if n.Network() != next.NetworkID() {
		t.Fatal("the node is not in the new network")
	}
}

// An init that fails after it wrote the key leaves no half-made node: the
// folder can take a node again. Files it found there it leaves alone.
func TestAFailedInitLeavesNoHalfMadeNode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a#b") // the database cannot open at a path with #
	if _, err := Init(dir, Setup{Name: "n"}); err == nil {
		t.Fatal("init at a path with # worked")
	}
	for _, f := range []string{nodeKeyFile, secretFile, dbFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s was left behind", f)
		}
	}

	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, secretFile), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(other, Setup{Name: "n"}); err == nil {
		t.Fatal("init over another secret worked")
	}
	if raw, err := os.ReadFile(filepath.Join(other, secretFile)); err != nil || string(raw) != "theirs" {
		t.Fatalf("the secret that was there: %q %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(other, nodeKeyFile)); err == nil {
		t.Error("the key of the failed init was left behind")
	}
}

// A database left in a folder belongs to another node: init does not take
// over its members and queue, and it leaves the database alone.
func TestInitRefusesAFolderWithADatabase(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, dbFile)
	if err := os.Mkdir(db, 0o700); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(db, "theirs")
	if err := os.WriteFile(mark, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(dir, Setup{Name: "n"}); err == nil || !strings.Contains(err.Error(), "already holds a node") {
		t.Fatalf("init over a database: %v", err)
	}
	if raw, err := os.ReadFile(mark); err != nil || string(raw) != "theirs" {
		t.Fatalf("the database that was there: %q %v", raw, err)
	}
	for _, f := range []string{nodeKeyFile, secretFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s was left behind", f)
		}
	}
}

// Only a key that is there already makes init say the folder holds a node.
// Another error (a folder the user cannot write to) comes back as it is.
func TestInitSaysAlreadyHoldsOnlyForAnExistingKey(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder the user cannot write to")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := Init(dir, Setup{Name: "n"})
	if err == nil {
		t.Fatal("init in a read-only folder worked")
	}
	if !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "already holds") {
		t.Fatalf("init in a read-only folder: %v", err)
	}
}

func TestAV1DirectoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	k, _ := identity.Generate()
	if err := k.Save(filepath.Join(dir, nodeKeyFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, v1KeyFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Options{Local: true}); err == nil || !strings.Contains(err.Error(), "v1") {
		t.Fatalf("a v1 directory: %v", err)
	}
}

func TestSubtasksNeedLeaveAndKeepTheirParent(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	helper := nw.join("helper", owner, worker)
	ctx := context.Background()

	post(t, owner, proto.TaskSpec{ID: "closed", Title: "no subtasks"})
	if j := next(t, worker); j == nil || j.Grant.Task.ID != "closed" {
		t.Fatalf("job: %+v", j)
	}
	sub := queue.NewTask{TaskSpec: proto.TaskSpec{ID: "part", Title: "a part"}}
	if _, err := worker.PostSub(owner.Key(), "closed", sub); !errors.Is(err, queue.ErrInvalid) {
		t.Fatalf("a subtask without leave: %v, want ErrInvalid", err)
	}
	if err := worker.Release(ctx, owner.Key(), "closed", "no subtasks allowed"); err != nil {
		t.Fatal(err)
	}
	if err := owner.Queue.Cancel("closed"); err != nil {
		t.Fatal(err)
	}

	post(t, owner, proto.TaskSpec{ID: "big", Title: "big", AllowSubtasks: true, Scope: proto.ScopeFiles})
	if j := next(t, worker); j == nil || j.Grant.Task.ID != "big" {
		t.Fatalf("job: %+v", j)
	}
	wide := queue.NewTask{TaskSpec: proto.TaskSpec{Title: "wide", Scope: proto.ScopeFull}}
	if _, err := worker.PostSub(owner.Key(), "big", wide); !errors.Is(err, queue.ErrInvalid) {
		t.Fatalf("a subtask wider than its parent: %v, want ErrInvalid", err)
	}
	if _, err := worker.PostSub(owner.Key(), "big", sub); err != nil {
		t.Fatal(err)
	}

	part := next(t, helper)
	if part == nil || part.Owner != worker.Key() || part.Grant.Task.Depth != 1 ||
		part.Grant.Task.Parent == nil || *part.Grant.Task.Parent != (proto.Parent{OwnerKey: owner.Key(), TaskID: "big"}) {
		t.Fatalf("the helper's job: %+v", part)
	}
	if _, err := helper.PostSub(worker.Key(), "part", queue.NewTask{TaskSpec: proto.TaskSpec{Title: "deeper"}}); !errors.Is(err, queue.ErrInvalid) {
		t.Fatalf("a subtask of a task that does not allow them: %v, want ErrInvalid", err)
	}
	if _, err := helper.Submit(ctx, worker.Key(), "part", Result{Summary: "part done"}); err != nil {
		t.Fatal(err)
	}
	receipt, err := worker.Queue.Accept("part")
	if err != nil {
		t.Fatal(err)
	}
	if _, s, err := proto.OpenReceipt(receipt); err != nil || s.Parent == nil || s.Parent.TaskID != "big" || s.WorkerKey != helper.Key() {
		t.Fatalf("the subtask's receipt must name its parent: %+v %v", s, err)
	}
}

func TestAMemberThatCallsUsIsSeen(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.join("worker", owner)
	post(t, owner, proto.TaskSpec{ID: "t1", Title: "one"})
	seen := func() int64 {
		peers, err := owner.Peers()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range peers {
			if p.NodeKey == worker.Key() {
				return p.LastSeen
			}
		}
		t.Fatal("the worker is not among the owner's peers")
		return 0
	}
	// The worker proved the secret to the owner when they met, but has
	// not called it for work yet.
	before := seen()
	nw.clock.add(time.Minute)
	if j := next(t, worker); j == nil {
		t.Fatal("no job")
	}
	if after := seen(); after <= before {
		t.Fatalf("last_seen did not move when the worker claimed: before %d, after %d", before, after)
	}
}

// Reach given only an address that does not answer still gets through on
// the addresses the node already knows for that member.
func TestReachWithADeadAddressFallsBackToWhatItKnows(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	worker := nw.node("worker", nw.secret)
	ctx := context.Background()
	if err := worker.Reach(ctx, owner.AddrInfo()); err != nil {
		t.Fatal(err)
	}
	pid := owner.AddrInfo().ID
	if err := worker.net.Host.Network().ClosePeer(pid); err != nil {
		t.Fatal(err)
	}
	// What libp2p knew about it is gone too, as after a restart: only the
	// addresses the member told this node (stored) are left.
	worker.net.Host.Peerstore().ClearAddrs(pid)
	dead, _ := ma.NewMultiaddr("/ip4/127.0.0.1/tcp/1")
	if err := worker.Reach(ctx, peer.AddrInfo{ID: pid, Addrs: []ma.Multiaddr{dead}}); err != nil {
		t.Fatalf("reach with a dead address: %v", err)
	}
	if p2p.DirectConn(worker.net.Host, pid) == nil {
		t.Fatal("no direct connection after reach")
	}
}

func TestRemoveDeletesTheNodeButKeepsWhatIsNamed(t *testing.T) {
	dir := t.TempDir()
	if err := Remove(dir); err == nil {
		t.Fatal("Remove on a directory with no node succeeded")
	}
	if _, err := Init(dir, Setup{Name: "n"}); err != nil {
		t.Fatal(err)
	}
	n, err := Open(dir, Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"keep.me", "other.file"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Remove(dir, "keep.me"); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 2 || left[0].Name() != "keep.me" || left[1].Name() != lockFile {
		t.Fatalf("left behind: %v", left)
	}
	if _, err := ReadSecret(dir); err == nil {
		t.Fatal("the secret is still there")
	}
	// a new node can be made in the same directory
	if _, err := Init(dir, Setup{Name: "again"}); err != nil {
		t.Fatalf("Init after Remove: %v", err)
	}
}
