package testutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// FakeClone is an in-memory-accounted clonevol.Backend over plain
// directories: Snapshot copies the tree, sizes are file sizes, Limit is
// recorded. Same error semantics as the real backend for missing paths.
type FakeClone struct {
	mu       sync.Mutex
	Limits   map[string]int64
	ReadOnly map[string]bool
	FreeB    int64
	Fail     map[string]error // op -> error (Snapshot, Delete, Total, Limit)
	shared   map[string]int64 // dst -> bytes copied from its source at snapshot
}

// NewFakeClone returns a fake with plenty of free space.
func NewFakeClone() *FakeClone {
	return &FakeClone{Limits: map[string]int64{}, ReadOnly: map[string]bool{}, FreeB: 1 << 40,
		Fail: map[string]error{}, shared: map[string]int64{}}
}

func (f *FakeClone) fail(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Fail[op]
}

// Name is "fake".
func (*FakeClone) Name() string { return "fake" }

// Check accepts any existing directory.
func (*FakeClone) Check(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New(dir + " is not a directory")
	}
	return nil
}

// Snapshot copies src to dst (empty dir for src "").
func (f *FakeClone) Snapshot(src, dst string, readOnly bool) error {
	if err := f.fail("Snapshot"); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return errors.New("snapshot: " + dst + " exists")
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	var n int64
	if src != "" {
		var err error
		if n, err = copyTree(src, dst); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.ReadOnly[dst], f.shared[dst] = readOnly, n
	f.mu.Unlock()
	return nil
}

func copyTree(src, dst string) (int64, error) {
	var n int64
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		n += int64(len(b))
		return os.WriteFile(to, b, 0o644)
	})
	return n, err
}

// Delete removes the tree (no error when absent).
func (f *FakeClone) Delete(path string) error {
	if err := f.fail("Delete"); err != nil {
		return err
	}
	f.mu.Lock()
	delete(f.ReadOnly, path)
	delete(f.Limits, path)
	delete(f.shared, path)
	f.mu.Unlock()
	return os.RemoveAll(path)
}

// Total is the tree's file bytes.
func (f *FakeClone) Total(path string) (int64, error) {
	if err := f.fail("Total"); err != nil {
		return 0, err
	}
	var n int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			i, err := d.Info()
			if err != nil {
				return err
			}
			n += i.Size()
		}
		return nil
	})
	return n, err
}

// Exclusive: total minus what the snapshot shared with its source.
func (f *FakeClone) Exclusive(path string) (int64, error) {
	t, err := f.Total(path)
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	s := f.shared[path]
	f.mu.Unlock()
	if t < s {
		return 0, nil
	}
	return t - s, nil
}

// Limit records the cap.
func (f *FakeClone) Limit(path string, bytes int64) error {
	if err := f.fail("Limit"); err != nil {
		return err
	}
	f.mu.Lock()
	f.Limits[path] = bytes
	f.mu.Unlock()
	return nil
}

// Free returns FreeB.
func (f *FakeClone) Free(string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.FreeB, nil
}

// Size implements clonevol.Sizer: a fixed 2 TiB file system (so the
// percentage defaults resolve to their caps), never smaller than free.
func (f *FakeClone) Size(string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return max(int64(2)<<40, f.FreeB), nil
}

// SetFree changes the reported free space.
func (f *FakeClone) SetFree(b int64) {
	f.mu.Lock()
	f.FreeB = b
	f.mu.Unlock()
}
