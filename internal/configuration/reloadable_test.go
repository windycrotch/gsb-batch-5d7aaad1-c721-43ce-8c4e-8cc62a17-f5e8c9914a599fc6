package configuration

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

var ctx = context.Background()

func newR(t *testing.T, opts ...Option) (*Reloadable, *DocSource) {
	t.Helper()
	src := &DocSource{ID: "git"}
	r := NewReloadable(append([]Option{WithSource(src)}, opts...)...)
	return r, src
}

func load(t *testing.T, r *Reloadable, src *DocSource, y string) {
	t.Helper()
	src.SetDoc([]byte(y))
	if err := r.Load(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLayers(t *testing.T) {
	r, src := newR(t,
		WithDefaults(map[string]any{"a": 1, "b": 1, "c": 1, "d": 1}),
		WithEnv(map[string]any{"c": 3, "d": 3}),
		WithFlags(map[string]any{"d": 4}))
	load(t, r, src, "b: 2\nc: 2\nd: 2\n")
	for k, want := range map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"} {
		if got := r.Get(k); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
	if _, err := r.Set("d", 5); err != nil || r.Get("d") != "5" {
		t.Fatalf("override on top: %s", r.Get("d"))
	}
}

// Documents are patches: absent keeps, null removes (falls back), explicit
// empty is a value.
func TestDocumentIsPatch(t *testing.T) {
	r, src := newR(t, WithDefaults(map[string]any{"x": "default"}))
	load(t, r, src, "x: one\ny: one\nlist: [a, b]\ntree: {p: 1, q: 2}\n")
	load(t, r, src, "y: two\n") // x, list, tree absent: kept
	if r.Get("x") != "one" || r.Get("y") != "two" || r.Get("list") != "[a, b]" || r.Get("tree.q") != "2" {
		t.Fatalf("absent must keep: x=%s y=%s list=%s q=%s", r.Get("x"), r.Get("y"), r.Get("list"), r.Get("tree.q"))
	}
	load(t, r, src, "x: ~\ntree: ~\nlist: []\n")
	if r.Get("x") != "default" {
		t.Fatalf("null falls back to the default: %s", r.Get("x"))
	}
	if r.Has("tree") || r.Has("tree.p") {
		t.Fatal("null removes a subtree")
	}
	if v, ok := r.Value("list"); !ok || !reflect.DeepEqual(v, []any{}) {
		t.Fatalf("explicit empty list is a value: %#v %v", v, ok)
	}
}

// A whole-document source replaces its layer and keeps explicit nulls as
// values (for consumers that give null its own meaning).
func TestWholeSourceKeepsNulls(t *testing.T) {
	src := &DocSource{ID: "whole"}
	r := NewReloadable(WithDefaults(map[string]any{"d": 1}), WithWholeSource(src))
	load(t, r, src, "a: 1\nb: {c: ~}\n")
	if v, ok := r.Value("b.c"); !ok || v != nil {
		t.Fatalf("null kept as a value: %#v %v", v, ok)
	}
	load(t, r, src, "b: {c: 2}\n")
	if r.Has("a") || r.Get("b.c") != "2" || r.Get("d") != "1" {
		t.Fatalf("whole document replaces the layer: a=%v b.c=%s d=%s", r.Has("a"), r.Get("b.c"), r.Get("d"))
	}
}

func TestUnchangedVersionNotReapplied(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "a: 1\n")
	n := 0
	r.OnChange([]string{AnyKey}, func(Change) { n++ })
	load(t, r, src, "a: 1\n")
	if n != 0 {
		t.Fatalf("same document notified %d times", n)
	}
}

// A runtime Set survives reloads until the source changes its own value
// for that key (edge-triggered).
func TestSetEdgeTriggered(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "max: 4\nother: a\n")
	old, _ := r.Set("max", 6)
	if old != 4 || r.Get("max") != "6" {
		t.Fatalf("set: old=%v now=%s", old, r.Get("max"))
	}
	load(t, r, src, "max: 4\nother: b\n") // same value for max: override stays
	if r.Get("max") != "6" {
		t.Fatalf("unchanged source value must not cancel Set: %s", r.Get("max"))
	}
	load(t, r, src, "max: 8\nother: b\n") // the source changed max: it wins
	if r.Get("max") != "8" {
		t.Fatalf("changed source value must win: %s", r.Get("max"))
	}
	r.Set("tree.a", 1)
	load(t, r, src, "tree: {a: 2}\n")
	if r.Get("tree.a") != "2" {
		t.Fatalf("nested: %s", r.Get("tree.a"))
	}
	// Remove drops the override only
	r.Set("other", "c")
	if old, _ := r.Remove("other"); old != "c" || r.Get("other") != "b" {
		t.Fatalf("remove: old=%v now=%s", old, r.Get("other"))
	}
	if _, err := r.Set("", 1); err == nil {
		t.Fatal("empty key accepted")
	}
}

func TestOnChange(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "profiles: {a: {max: 1, min: 0}, b: {max: 1}}\nlog: info\n")
	var got []Change
	unsub := r.OnChange([]string{"profiles.*.max"}, func(c Change) { got = append(got, c) })
	var all int
	r.OnChange([]string{AnyKey}, func(Change) { all++ })
	load(t, r, src, "profiles: {a: {max: 2, min: 1}, b: {max: 3}}\nlog: debug\n")
	if len(got) != 1 || !reflect.DeepEqual(got[0].Keys, []string{"profiles.a.max", "profiles.b.max"}) {
		t.Fatalf("one call per change set with the matching keys: %+v", got)
	}
	if got[0].Old.Get("profiles.a.max") != "1" || got[0].New.Get("profiles.a.max") != "2" {
		t.Fatal("old/new snapshots")
	}
	if all != 1 {
		t.Fatalf("AnyKey: %d", all)
	}
	unsub()
	load(t, r, src, "profiles: {a: {max: 9}}\n")
	if len(got) != 1 {
		t.Fatal("unsubscribed handler called")
	}
	// removal of a whole profile is a change of its keys
	var removed []string
	r.OnChange([]string{"profiles.*"}, func(c Change) { removed = c.Keys })
	load(t, r, src, "profiles: {b: ~}\n")
	if !reflect.DeepEqual(removed, []string{"profiles.b.max"}) || r.Has("profiles.b") {
		t.Fatalf("profile removal: %v", removed)
	}
}

func TestHandlerPanicIsolated(t *testing.T) {
	obs := &recObs{}
	r, src := newR(t, WithObserver(obs))
	ran := false
	r.OnChange([]string{AnyKey}, func(Change) { panic("boom") })
	r.OnChange([]string{AnyKey}, func(Change) { ran = true })
	load(t, r, src, "a: 1\n")
	if !ran || obs.panics != 1 {
		t.Fatalf("ran=%v panics=%d", ran, obs.panics)
	}
}

func TestLoadErrorKeepsLayer(t *testing.T) {
	obs := &recObs{}
	bad := &failSource{}
	good := &DocSource{ID: "good"}
	r := NewReloadable(WithSource(bad), WithSource(good), WithObserver(obs))
	good.SetDoc([]byte("g: 1\n"))
	bad.doc, bad.err = "b: 1\n", nil
	if err := r.Load(ctx); err != nil {
		t.Fatal(err)
	}
	bad.doc = "b: [unclosed"
	good.SetDoc([]byte("g: 2\n"))
	err := r.Load(ctx)
	if err == nil || r.Get("b") != "1" || r.Get("g") != "2" {
		t.Fatalf("unparsable doc must keep its layer, others apply: err=%v b=%s g=%s", err, r.Get("b"), r.Get("g"))
	}
	bad.err = errors.New("unreachable")
	if err := r.Load(ctx); err == nil || r.Get("b") != "1" {
		t.Fatalf("fetch error: %v", err)
	}
	if obs.failed != 2 || obs.loaded < 2 {
		t.Fatalf("observer: %+v", obs)
	}
}

func TestSubView(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "profiles: {a: {max: 1, runner: {image: x}}}\n")
	p := r.Sub("profiles.a")
	if p.Get("max") != "1" || p.Sub("runner").Get("image") != "x" || !reflect.DeepEqual(p.Keys(AnyKey), []string{"max", "runner.image"}) {
		t.Fatalf("sub reads: %s %v", p.Get("max"), p.Keys(AnyKey))
	}
	var keys []string
	var oldMax string
	p.OnChange([]string{"max"}, func(c Change) { keys, oldMax = c.Keys, c.Old.Get("max") })
	load(t, r, src, "profiles: {a: {max: 2}}\n")
	if p.Get("max") != "2" || !reflect.DeepEqual(keys, []string{"max"}) || oldMax != "1" {
		t.Fatalf("sub is live and relative: %s %v %s", p.Get("max"), keys, oldMax)
	}
	if _, err := p.Set("max", 7); err != nil || r.Get("profiles.a.max") != "7" {
		t.Fatal("sub Set is prefixed")
	}
	snap := p.Snapshot()
	load(t, r, src, "profiles: {a: {max: 3}}\n")
	if snap.Get("max") != "7" {
		t.Fatal("snapshot of a sub view is frozen")
	}
}

func TestTypedGet(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "n: 5\ns: \"7\"\nb: \"true\"\nd: 30m\nl: [a, b]\nm: {x: 1}\nbad: abc\nf: 1.5\n")
	if v, err := Get[int](r, "n"); err != nil || v != 5 {
		t.Fatal("int", v, err)
	}
	if v, err := Get[int](r, "s"); err != nil || v != 7 {
		t.Fatal("string to int", v, err)
	}
	if v, err := Get[bool](r, "b"); err != nil || !v {
		t.Fatal("bool", v, err)
	}
	if v, err := Get[time.Duration](r, "d"); err != nil || v != 30*time.Minute {
		t.Fatal("duration", v, err)
	}
	if v, err := Get[[]string](r, "l"); err != nil || !reflect.DeepEqual(v, []string{"a", "b"}) {
		t.Fatal("list", v, err)
	}
	if v, err := Get[map[string]int](r, "m"); err != nil || v["x"] != 1 {
		t.Fatal("map", v, err)
	}
	if v, err := Get[string](r, "n"); err != nil || v != "5" {
		t.Fatal("int to string", v, err)
	}
	if v, err := Get[float64](r, "f"); err != nil || v != 1.5 {
		t.Fatal("float", v, err)
	}
	if _, err := Get[int](r, "bad"); err == nil {
		t.Fatal("wrong type must error")
	}
	if _, err := Get[int](r, "missing"); err == nil {
		t.Fatal("missing must error")
	}
	if GetOr(r, "bad", 9) != 9 || GetOr(r, "missing", 8) != 8 || GetOr(r, "n", 1) != 5 {
		t.Fatal("GetOr")
	}
	type S struct {
		X int `yaml:"x"`
	}
	if v, err := Get[S](r, "m"); err != nil || v.X != 1 {
		t.Fatal("struct", v, err)
	}
}

// Lock-free readers during concurrent reloads see whole snapshots: a
// document always sets a and b to the same number.
func TestConcurrentReadersNoTornReads(t *testing.T) {
	r, src := newR(t)
	load(t, r, src, "a: 0\nb: 0\n")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s := r.Snapshot()
				if s.Get("a") != s.Get("b") {
					t.Error("torn read")
					return
				}
			}
		}()
	}
	for i := 1; i <= 200; i++ {
		n := []byte("a: " + itoa(i) + "\nb: " + itoa(i) + "\n")
		src.SetDoc(n)
		_ = r.Load(ctx)
		if i%3 == 0 {
			_, _ = r.Set("c", i)
		}
	}
	close(stop)
	wg.Wait()
}

func TestStatic(t *testing.T) {
	s, err := NewStaticYAML("a: {b: 1}\n")
	if err != nil || s.Get("a.b") != "1" || s.Load(ctx) != nil {
		t.Fatal("static", err)
	}
	var keys []string
	s.OnChange([]string{"a.*"}, func(c Change) { keys = c.Keys })
	if old, _ := s.Set("a.b", 2); old != 1 || s.Get("a.b") != "2" || !reflect.DeepEqual(keys, []string{"a.b"}) {
		t.Fatalf("static set: %v %s %v", old, s.Get("a.b"), keys)
	}
	if old, _ := s.Remove("a.b"); old != 2 || s.Has("a.b") {
		t.Fatal("static remove")
	}
	if NewStatic(nil).Has("x") || NewStatic(map[string]any{"x": map[string]any{"y": 1}}).Sub("x").Get("y") != "1" {
		t.Fatal("NewStatic")
	}
	if _, err := NewStaticYAML("- a"); err == nil {
		t.Fatal("bad yaml")
	}
	frozen := s.Snapshot()
	if _, err := frozen.Set("a", 1); !errors.Is(err, ErrReadOnly) || frozen.Load(ctx) != ErrReadOnly {
		t.Fatal("snapshot is read-only")
	}
}

type recObs struct {
	mu                     sync.Mutex
	loaded, failed, panics int
}

func (o *recObs) Loaded(string, string, int)    { o.mu.Lock(); o.loaded++; o.mu.Unlock() }
func (o *recObs) LoadFailed(string, error)      { o.mu.Lock(); o.failed++; o.mu.Unlock() }
func (o *recObs) HandlerPanicked([]string, any) { o.mu.Lock(); o.panics++; o.mu.Unlock() }

type failSource struct {
	doc string
	err error
}

func (f *failSource) Name() string { return "fail" }
func (f *failSource) Fetch(context.Context) ([]byte, string, error) {
	if f.err != nil {
		return nil, "", f.err
	}
	return []byte(f.doc), "", nil
}

func itoa(i int) string {
	b := []byte{}
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	if len(b) == 0 {
		return "0"
	}
	return string(b)
}

func TestDiff(t *testing.T) {
	a, _ := NewStaticYAML("x: 1\ngone: g\nsecret: s1\n")
	b, _ := NewStaticYAML("x: 2\nnew: n\nsecret: s2\n")
	got := Diff(a, b, func(k string) bool { return k == "secret" })
	want := []string{"+new: n", "-gone: g", "secret: *** -> ***", "x: 1 -> 2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diff\n got %v\nwant %v", got, want)
	}
	if len(Diff(a, a, nil)) != 0 {
		t.Fatal("no changes")
	}
}

func TestStaticReplace(t *testing.T) {
	s := NewStatic(map[string]any{"a": 1, "b": map[string]any{"c": 1}})
	var keys []string
	s.OnChange([]string{AnyKey}, func(c Change) { keys = c.Keys })
	s.Replace(map[string]any{"a": 1, "d": 2})
	if !reflect.DeepEqual(keys, []string{"b.c", "d"}) || s.Has("b") || s.Get("d") != "2" {
		t.Fatalf("replace: %v", keys)
	}
	keys = nil
	s.Replace(map[string]any{"a": 1, "d": 2})
	if keys != nil {
		t.Fatal("unchanged replace notified")
	}
	s.Replace(nil)
	if s.Has("a") {
		t.Fatal("nil replace empties")
	}
}
