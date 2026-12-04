package clonevol

// Free-space policy (rfc GHA-032 amendment, owner 2026-11-20). Every layer
// that a cloned volume can fill is checked: the pool's file system and,
// for a sparse managed image, also the host file system holding the image
// file (it grows as the image is written). Per layer:
//
//	warn     free below it: alarm (log + metric); nothing else changes
//	reserve  free below it: new runners that would write to the pool are
//	         held back (their jobs stay queued) and nothing is promoted;
//	         resumes only once free is back above resume (hysteresis)
//	slack    never handed out: the reserve is counted on top of it, so a
//	         layer at its reserve still has the whole slack left (room to
//	         log in and repair)
//
// Defaults: warn = slack + 20% of the layer's size; reserve = slack +
// min(5 GiB, 20% of size); slack = 1 GiB; resume = slack + 1.5 x the
// reserve part (found live: a reserve counted from zero left only 1.4 GiB
// above a 1 GiB slack on a 12 GiB pool, less than one runner writes).

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// Level is a free-space threshold: a fixed size or a percentage of the
// layer's size. The zero value is "use the default".
type Level struct {
	Bytes   int64
	Percent float64 // 0..100
	set     bool
}

// Of resolves the level for a layer of size bytes.
func (l Level) Of(size int64) int64 {
	if l.Percent > 0 {
		return int64(float64(size) * l.Percent / 100)
	}
	return l.Bytes
}

// IsSet: configured (not the default).
func (l Level) IsSet() bool { return l.set }

// ParseLevel parses "5GiB", "512MiB", "20%" ("" = default). parseSize is
// the caller's size parser (config.ParseSize), kept out of this package.
func ParseLevel(s string, parseSize func(string) (int64, error)) (Level, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Level{}, nil
	}
	if p, ok := strings.CutSuffix(s, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || v <= 0 || v >= 100 {
			return Level{}, fmt.Errorf("%q: a percentage must be between 0 and 100", s)
		}
		return Level{Percent: v, set: true}, nil
	}
	b, err := parseSize(s)
	if err != nil || b <= 0 {
		return Level{}, fmt.Errorf("%q: a size (e.g. 5GiB) or a percentage of the file system (e.g. 20%%)", s)
	}
	return Level{Bytes: b, set: true}, nil
}

// SpacePolicy: the levels, the same for every layer of a volume.
type SpacePolicy struct {
	Warn, Reserve, Slack Level
}

// Default levels.
const (
	defaultReserveCap = 5 << 30
	defaultPercent    = 20
	defaultSlack      = 1 << 30
)

// Thresholds are a policy resolved for one layer: free-space levels in
// bytes, each already including the slack.
type Thresholds struct {
	Warn, Reserve, Resume, Slack int64
}

// For resolves the policy for a layer of size bytes.
func (p SpacePolicy) For(size int64) Thresholds {
	slack := int64(defaultSlack)
	if p.Slack.IsSet() {
		slack = p.Slack.Of(size)
	}
	reserve := min(int64(defaultReserveCap), size*defaultPercent/100)
	if p.Reserve.IsSet() {
		reserve = p.Reserve.Of(size)
	}
	warn := size * defaultPercent / 100
	if p.Warn.IsSet() {
		warn = p.Warn.Of(size)
	}
	warn = max(warn, reserve)
	return Thresholds{Warn: slack + warn, Reserve: slack + reserve, Resume: slack + reserve + reserve/2, Slack: slack}
}

// Layer is one file system a volume can fill.
type Layer struct {
	Name string // "pool" | "host"
	// Stat returns the file system's size and free bytes.
	Stat func() (size, free int64, err error)
}

// SpaceState is one layer's latest reading.
type SpaceState struct {
	Layer       string
	Size, Free  int64
	T           Thresholds
	Warn, Short bool // below warn; below reserve (held until above resume)
	Err         error
}

// Space tracks a volume's layers with hysteresis. Safe for concurrent use.
type Space struct {
	policy SpacePolicy
	layers []Layer

	mu    sync.Mutex
	state map[string]SpaceState
}

// NewSpace watches layers under policy.
func NewSpace(policy SpacePolicy, layers ...Layer) *Space {
	return &Space{policy: policy, layers: layers, state: map[string]SpaceState{}}
}

// Check reads every layer and updates the states; it returns them in
// layer order. A layer that can't be read keeps its previous Short state
// (unknown is not "plenty of space", nor a reason to stop everything).
func (s *Space) Check() []SpaceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SpaceState, 0, len(s.layers))
	for _, l := range s.layers {
		prev := s.state[l.Name]
		st := SpaceState{Layer: l.Name, Short: prev.Short}
		size, free, err := l.Stat()
		if err != nil {
			st.Err, st.Size, st.Free, st.T = err, prev.Size, prev.Free, prev.T
			s.state[l.Name] = st
			out = append(out, st)
			continue
		}
		st.Size, st.Free, st.T = size, free, s.policy.For(size)
		st.Warn = free < st.T.Warn
		switch {
		case free < st.T.Reserve:
			st.Short = true
		case free >= st.T.Resume:
			st.Short = false
		}
		s.state[l.Name] = st
		out = append(out, st)
	}
	return out
}

// Short reports whether any layer is below its reserve (as of the last
// Check), and which.
func (s *Space) Short() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.layers {
		if s.state[l.Name].Short {
			return true, l.Name
		}
	}
	return false, ""
}

// Room: whether n more bytes fit above every layer's reserve (a zfs
// promotion copies the base: it must not push a layer below its reserve).
func (s *Space) Room(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.layers {
		st, ok := s.state[l.Name]
		if ok && st.Err == nil && st.Free-n < st.T.Reserve {
			return false
		}
	}
	return true
}
