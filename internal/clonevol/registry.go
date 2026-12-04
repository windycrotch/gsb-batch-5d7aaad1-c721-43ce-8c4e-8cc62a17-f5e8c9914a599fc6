package clonevol

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Factory creates a backend that runs its commands through x.
type Factory func(x Exec) Backend

// Info describes a registered backend for config validation, help and the
// schema (no backend package imports needed there).
type Info struct {
	Name string
	// Summary: one line for -h and the schema.
	Summary string
	// ImageFS: the diskimg file system this backend can live on when the
	// daemon manages uri as an image (source.clone.image); "" = no managed
	// image (the operator provides the file system).
	ImageFS string
}

type entry struct {
	info Info
	new  Factory
}

var (
	regMu    sync.RWMutex
	registry = map[string]entry{}
)

// Register adds a backend; called from init. A duplicate name is a
// programming error.
func Register(info Info, f Factory) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[info.Name]; dup {
		panic("clonevol: duplicate backend " + info.Name)
	}
	registry[info.Name] = entry{info: info, new: f}
}

// New returns the backend registered under name.
func New(name string, x Exec) (Backend, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	e, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("clone backend %q is not available (have: %s)", name, strings.Join(namesLocked(), ", "))
	}
	return e.new(x), nil
}

// Lookup returns a registered backend's Info.
func Lookup(name string) (Info, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	e, ok := registry[name]
	return e.info, ok
}

// Names lists the registered backends, sorted.
func Names() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	return namesLocked()
}

func namesLocked() []string {
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func init() {
	Register(Info{Name: "btrfs", ImageFS: "btrfs",
		Summary: "btrfs subvolume snapshots; growth quota as a qgroup limit (simple quotas, enabled automatically)"},
		func(x Exec) Backend { return Btrfs{X: x} })
	Register(Info{Name: "zfs",
		Summary: "zfs datasets and clones; refquota; needs zfs allow delegation to the daemon user"},
		func(x Exec) Backend { return &ZFS{X: x} })
}
