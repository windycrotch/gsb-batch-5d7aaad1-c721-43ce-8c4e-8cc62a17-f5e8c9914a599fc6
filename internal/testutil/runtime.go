// Package testutil holds fakes shared by tests of several packages (AGENTS.md
// §4: fakes live in a dedicated test-util package). Production code never
// imports it.
package testutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Fake is an in-memory runtime.Backend for tests.
var (
	_ runtime.Backend        = (*Fake)(nil)
	_ runtime.VolumeAttacher = (*Fake)(nil)
	_ runtime.FileReader     = (*Fake)(nil)
	_ runtime.PidSource      = (*Fake)(nil)
)

// FakeName is the fake backend's runtime name.
const FakeName = "fake"

// Name implements runtime.Backend.
func (f *Fake) Name() string { return FakeName }

// InventoryScope implements runtime.Inventory: each fake counts its own.
func (f *Fake) InventoryScope() string { return fmt.Sprintf("fake-%p", f) }

// Capabilities implements runtime.Backend: everything (tests that need a
// missing ability use Minimal).
func (f *Fake) Capabilities() runtime.Capabilities {
	return runtime.Capabilities{Isolation: runtime.IsolationContainerUserns, HostKernel: true, NestedDocker: true,
		NestedNamespaces: true, LiveVolumes: true, StartVolumes: true, NoexecVolumes: true, DiskCap: true,
		Floors: true, IOLimits: true, Stats: true}
}

// Preflight implements runtime.Backend.
func (f *Fake) Preflight(context.Context, runtime.PreflightSpec) error { return nil }

// Attacher implements runtime.VolumeAttacher with the container's fake pid.
func (f *Fake) Attacher(ctx context.Context, h runtime.Handle) (func(*runtime.JobVolume, string, []string) (string, error), error) {
	pid, err := f.Pid(ctx, h)
	if err != nil {
		return nil, err
	}
	return func(v *runtime.JobVolume, runner string, key []string) (string, error) {
		return v.Attach(runner, key, pid)
	}, nil
}

// Minimal wraps a Fake and exposes only the mandatory Backend methods (no
// VolumeAttacher, FileReader, PidSource): the "ability missing" paths.
type Minimal struct{ F *Fake }

var _ runtime.Backend = Minimal{}

// Name implements runtime.Backend.
func (m Minimal) Name() string { return "minimal" }

// Capabilities implements runtime.Backend: no live volumes, no stats.
func (m Minimal) Capabilities() runtime.Capabilities {
	c := m.F.Capabilities()
	c.LiveVolumes, c.Stats = false, false
	return c
}

// Preflight implements runtime.Backend.
func (m Minimal) Preflight(ctx context.Context, p runtime.PreflightSpec) error {
	return m.F.Preflight(ctx, p)
}

// Start implements runtime.Lifecycle.
func (m Minimal) Start(ctx context.Context, s runtime.RunnerSpec) (runtime.Handle, error) {
	return m.F.Start(ctx, s)
}

// Wait implements runtime.Lifecycle.
func (m Minimal) Wait(ctx context.Context, h runtime.Handle) error { return m.F.Wait(ctx, h) }

// Remove implements runtime.Lifecycle.
func (m Minimal) Remove(ctx context.Context, h runtime.Handle, owner string) error {
	return m.F.Remove(ctx, h, owner)
}

// List implements runtime.Inventory.
func (m Minimal) List(ctx context.Context, owner string) ([]runtime.Container, error) {
	return m.F.List(ctx, owner)
}

// CountManaged implements runtime.Inventory.
func (m Minimal) CountManaged(ctx context.Context) (int, error) { return m.F.CountManaged(ctx) }

// InventoryScope implements runtime.Inventory.
func (m Minimal) InventoryScope() string { return m.F.InventoryScope() }

// Fake is an in-memory runtime.Backend for tests.
type Fake struct {
	mu       sync.Mutex
	seq      int
	byID     map[string]*fakeC
	StartErr error
	WaitErrs int
	Started  []runtime.RunnerSpec
	Removed  []string
	Files    map[string][]byte // "<id>:<path>" -> content (ReadFile)
}

type fakeC struct {
	c     runtime.Container
	set   string
	done  chan struct{}
	image string
}

// NewFake returns an empty fake runtime.
func NewFake() *Fake { return &Fake{byID: map[string]*fakeC{}} }

// Start records the spec and creates a running fake container.
func (f *Fake) Start(_ context.Context, s runtime.RunnerSpec) (runtime.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StartErr != nil {
		return runtime.Handle{}, f.StartErr
	}
	f.seq++
	id := fmt.Sprintf("cid-%d", f.seq)
	f.byID[id] = &fakeC{c: runtime.Container{Handle: FakeHandle(id), Name: s.Name, Running: true, Created: time.Now(), CacheToken: s.RegistryCache.Token}, set: s.Owner, done: make(chan struct{}), image: s.Image}
	f.Started = append(f.Started, s)
	return FakeHandle(id), nil
}

// FakeHandle is the handle of fake container id.
func FakeHandle(id string) runtime.Handle { return runtime.Handle{Backend: FakeName, ID: id} }

// Remove deletes the container, refusing ones that belong to another owner.
func (f *Fake) Remove(_ context.Context, h runtime.Handle, set string) error {
	id := h.ID
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.byID[id]; ok {
		if c.set != set {
			return fmt.Errorf("refusing to remove %s: not a %s runner", id, set)
		}
		if c.c.Running {
			close(c.done)
		}
		delete(f.byID, id)
	}
	f.Removed = append(f.Removed, id)
	return nil
}

// RemovedIDs returns the ids Remove was called for (a copy, race-free).
func (f *Fake) RemovedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Removed...)
}

// List returns containers for the scale set.
func (f *Fake) List(_ context.Context, set string) ([]runtime.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []runtime.Container
	for _, c := range f.byID {
		if c.set == set {
			out = append(out, c.c)
		}
	}
	return out, nil
}

// Wait blocks until Exit or Remove is called for the container. If WaitErrs > 0,
// that many calls fail immediately (simulating a broken wait stream).
func (f *Fake) Wait(ctx context.Context, h runtime.Handle) error {
	id := h.ID
	f.mu.Lock()
	if f.WaitErrs > 0 {
		f.WaitErrs--
		f.mu.Unlock()
		return fmt.Errorf("wait stream broken")
	}
	c, ok := f.byID[id]
	f.mu.Unlock()
	if !ok {
		return nil
	}
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pid returns a fake pid for running containers.
// ImageInfo implements runtime.ImageInspector: the spec's image, with
// version "fake-<tag>" (tests check it reaches logs and metrics).
func (f *Fake) ImageInfo(_ context.Context, h runtime.Handle) (runtime.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.byID[h.ID]
	if !ok {
		return runtime.ImageInfo{}, errors.New("no such container")
	}
	tag := c.image
	if i := strings.LastIndex(tag, ":"); i >= 0 {
		tag = tag[i+1:]
	}
	return runtime.ImageInfo{Ref: c.image, ID: "sha256:fake", Version: "fake-" + tag}, nil
}

func (f *Fake) Pid(_ context.Context, h runtime.Handle) (int, error) {
	id := h.ID
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.byID[id]; ok && c.c.Running {
		return 4242, nil
	}
	return 0, fmt.Errorf("container %s is not running", id)
}

// FakeMounter records mount operations for tests.
type FakeMounter struct {
	mu       sync.Mutex
	Shared   []string
	Attached map[string]string // dst -> src
	Pids     map[string]int
	Opts     map[string][2]bool // dst -> {readOnly, noExec}
	Detached []string
	Attaches int // successful AttachIDMapped calls
	Err      error
	// Block, if non-nil, is received from at the start of every
	// AttachIDMapped so a test can stall an attach on purpose.
	Block chan struct{}
}

func (m *FakeMounter) EnsureShared(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Shared = append(m.Shared, dir)
	return nil
}

func (m *FakeMounter) AttachIDMapped(src, dst string, pid int, readOnly, noExec bool) error {
	m.mu.Lock()
	blk := m.Block
	m.mu.Unlock()
	if blk != nil {
		<-blk
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	if m.Attached == nil {
		m.Attached, m.Pids, m.Opts = map[string]string{}, map[string]int{}, map[string][2]bool{}
	}
	m.Attached[dst], m.Pids[dst], m.Opts[dst] = src, pid, [2]bool{readOnly, noExec}
	m.Attaches++
	return nil
}

// AttachCount returns how many attaches succeeded.
func (m *FakeMounter) AttachCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Attaches
}

func (m *FakeMounter) Detach(dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Attached, dst)
	m.Detached = append(m.Detached, dst)
	return nil
}

// AttachedSrc returns what is attached on dst.
func (m *FakeMounter) AttachedSrc(dst string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Attached[dst]
}

// CountManaged counts running containers of all owners.
func (f *Fake) CountManaged(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.byID {
		if c.c.Running {
			n++
		}
	}
	return n, nil
}

// Exit simulates the runner process exiting.
func (f *Fake) Exit(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.byID[id]; ok && c.c.Running {
		c.c.Running = false
		close(c.done)
	}
}

// Add injects a pre-existing container (e.g. leftover from a previous daemon run).
func (f *Fake) Add(set string, c runtime.Container) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[c.ID] = &fakeC{c: c, set: set, done: make(chan struct{})}
}

// Count returns how many containers exist.
func (f *Fake) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.byID)
}

// IDs returns all container IDs.
func (f *Fake) IDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for id := range f.byID {
		out = append(out, id)
	}
	return out
}

// ReadFile returns Files[id+":"+path] (set by tests).
func (f *Fake) ReadFile(_ context.Context, h runtime.Handle, path string) ([]byte, error) {
	id := h.ID
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.Files[id+":"+path]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("no such file %s in %s", path, id)
}

// SetFile makes ReadFile(id, path) return content.
func (f *Fake) SetFile(id, path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Files == nil {
		f.Files = map[string][]byte{}
	}
	f.Files[id+":"+path] = []byte(content)
}
