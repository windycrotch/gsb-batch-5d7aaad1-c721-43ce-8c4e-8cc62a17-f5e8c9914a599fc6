package configuration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Observer receives load events (map to metrics; the module has no metrics
// dependency). All methods may be called from the reloader goroutine.
type Observer interface {
	Loaded(source, version string, changedKeys int)
	LoadFailed(source string, err error)
	HandlerPanicked(patterns []string, recovered any)
}

// Option configures a Reloadable.
type Option func(*Reloadable)

// WithDefaults sets the lowest layer.
func WithDefaults(tree map[string]any) Option {
	return func(r *Reloadable) { r.defaults = patch(map[string]any{}, normalize(tree).(map[string]any)) }
}

// WithSource adds a source layer (order of options = layer order). Its
// documents are patches (absent keeps, null removes).
func WithSource(s Source) Option {
	return func(r *Reloadable) { r.sources = append(r.sources, &layer{src: s, tree: map[string]any{}}) }
}

// WithWholeSource adds a source whose every document is the whole layer:
// it replaces the previous one (an absent key is gone) and explicit nulls
// are kept as values, for a consumer that gives null its own meaning
// (e.g. "reset an inherited value"). Read them with Value (nil, true).
func WithWholeSource(s Source) Option {
	return func(r *Reloadable) {
		r.sources = append(r.sources, &layer{src: s, tree: map[string]any{}, whole: true})
	}
}

// WithEnv / WithFlags set the fixed layers above the sources (trees built
// by the consumer from its env and flags).
func WithEnv(tree map[string]any) Option {
	return func(r *Reloadable) { r.env = patch(map[string]any{}, normalize(tree).(map[string]any)) }
}

func WithFlags(tree map[string]any) Option {
	return func(r *Reloadable) { r.flags = patch(map[string]any{}, normalize(tree).(map[string]any)) }
}

// WithLogger sets the logger (default: discard).
func WithLogger(l *slog.Logger) Option { return func(r *Reloadable) { r.log = l } }

// WithObserver sets the load observer.
func WithObserver(o Observer) Option { return func(r *Reloadable) { r.obs = o } }

// Reloadable is the real Configuration: layered, reloadable, observable.
// Readers are lock-free (atomic snapshot); Load, Set and Remove are
// serialized.
type Reloadable struct {
	cur atomic.Pointer[frozen]

	mu        sync.Mutex // serializes Load/Set/Remove (and guards the layers)
	defaults  map[string]any
	sources   []*layer
	env       map[string]any
	flags     map[string]any
	overrides map[string]any // flat: key -> value (runtime Set)
	handlers  handlers
	log       *slog.Logger
	obs       Observer
}

// layer is one source's accumulated tree (patches applied) and the last
// version and flat values it delivered (for the edge-triggered overrides).
type layer struct {
	src     Source
	tree    map[string]any
	version string
	whole   bool // documents replace the layer; nulls kept (WithWholeSource)
}

// NewReloadable builds a Reloadable; call Load before reading.
func NewReloadable(opts ...Option) *Reloadable {
	r := &Reloadable{defaults: map[string]any{}, env: map[string]any{}, flags: map[string]any{},
		overrides: map[string]any{}, log: slog.New(slog.DiscardHandler)}
	for _, o := range opts {
		o(r)
	}
	r.handlers.onPanic = func(p []string, rec any) {
		r.log.Error("configuration handler panicked", "err", panicError(p, rec))
		if r.obs != nil {
			r.obs.HandlerPanicked(p, rec)
		}
	}
	r.cur.Store(&frozen{tree: r.effective()})
	return r
}

func (r *Reloadable) snap() *frozen { return r.cur.Load() }

// effective merges every layer (caller holds mu, or construction).
func (r *Reloadable) effective() map[string]any {
	t := r.defaults
	for _, l := range r.sources {
		t = merge(t, l.tree)
	}
	t = merge(t, r.env)
	t = merge(t, r.flags)
	for k, v := range r.overrides {
		t = clone(t)
		setPath(t, k, cloneValue(v))
	}
	return t
}

// Load fetches every source and applies each changed one as a patch. A
// source that fails to fetch or parse keeps its previous layer; the error
// is reported (all errors joined) but the others still apply.
func (r *Reloadable) Load(ctx context.Context) error {
	r.mu.Lock()
	var errs []error
	for _, l := range r.sources {
		if err := r.loadLayer(ctx, l); err != nil {
			errs = append(errs, err)
		}
	}
	old, next := r.swap()
	r.mu.Unlock()
	r.handlers.notify(old, next)
	return errors.Join(errs...)
}

// loadLayer fetches one source; unchanged versions are skipped. Overrides
// on keys whose value this source changed are dropped (edge-triggered).
func (r *Reloadable) loadLayer(ctx context.Context, l *layer) error {
	b, ver, err := l.src.Fetch(ctx)
	if err == nil && ver != "" && ver == l.version {
		return nil
	}
	var p map[string]any
	if err == nil {
		p, err = parseDoc(b)
	}
	if err != nil {
		err = fmt.Errorf("configuration: source %s: %w", l.src.Name(), err)
		r.log.Error("configuration load failed", "source", l.src.Name(), "err", err)
		if r.obs != nil {
			r.obs.LoadFailed(l.src.Name(), err)
		}
		return err
	}
	next := patch(l.tree, p)
	if l.whole {
		next = p
	}
	changed := changedKeys(l.tree, next)
	for _, k := range changed {
		r.dropOverridesAt(k)
	}
	l.tree, l.version = next, ver
	if r.obs != nil {
		r.obs.Loaded(l.src.Name(), ver, len(changed))
	}
	return nil
}

// dropOverridesAt removes overrides on key or below or above it (a source
// changing "a.b" cancels a Set of "a.b", "a.b.c" and "a").
func (r *Reloadable) dropOverridesAt(key string) {
	for k := range r.overrides {
		if match(k, key) || match(key, k) {
			delete(r.overrides, k)
		}
	}
}

// swap publishes the effective tree (caller holds mu).
func (r *Reloadable) swap() (old, next *frozen) {
	old = r.snap()
	next = &frozen{tree: r.effective()}
	r.cur.Store(next)
	return old, next
}

func (r *Reloadable) Set(key string, v any) (any, error) {
	if key == "" {
		return nil, errors.New("configuration: Set needs a key")
	}
	return r.override(key, func() { r.overrides[key] = normalize(v) })
}

func (r *Reloadable) Remove(key string) (any, error) {
	return r.override(key, func() { delete(r.overrides, key) })
}

func (r *Reloadable) override(key string, edit func()) (any, error) {
	r.mu.Lock()
	prev, _ := r.snap().Value(key)
	edit()
	old, next := r.swap()
	r.mu.Unlock()
	r.handlers.notify(old, next)
	return prev, nil
}

func (r *Reloadable) Get(key string) string           { return r.snap().Get(key) }
func (r *Reloadable) Value(key string) (any, bool)    { return r.snap().Value(key) }
func (r *Reloadable) Has(key string) bool             { return r.snap().Has(key) }
func (r *Reloadable) Keys(pattern string) []string    { return r.snap().Keys(pattern) }
func (r *Reloadable) Snapshot() Configuration         { return r.snap() }
func (r *Reloadable) Sub(prefix string) Configuration { return &sub{parent: r, prefix: prefix} }

func (r *Reloadable) OnChange(patterns []string, fn func(Change)) func() {
	return r.handlers.add(patterns, fn)
}

var _ Configuration = (*Reloadable)(nil)
