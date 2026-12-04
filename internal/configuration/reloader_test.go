package configuration

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type countConfig struct {
	Static
	mu    sync.Mutex
	n     int
	errs  []error
	loads chan struct{}
}

func (c *countConfig) Load(ctx context.Context) error {
	c.mu.Lock()
	var err error
	if c.n < len(c.errs) {
		err = c.errs[c.n]
	}
	c.n++
	c.mu.Unlock()
	c.loads <- struct{}{}
	return err
}

func TestReloaderTriggerAndInterval(t *testing.T) {
	c := &countConfig{loads: make(chan struct{}, 10)}
	r := NewReloader(c, 0, time.Second) // trigger only
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	r.Trigger()
	r.Trigger() // coalesced while one is pending
	select {
	case <-c.loads:
	case <-time.After(2 * time.Second):
		t.Fatal("trigger did not load")
	}
	cancel()
	<-done
}

func TestReloaderBackoffAndJitter(t *testing.T) {
	r := NewReloader(nil, 10*time.Minute, 0)
	for i := 0; i < 100; i++ {
		d := r.next(0)
		if d < 9*time.Minute || d > 11*time.Minute {
			t.Fatalf("jitter out of ±10%%: %v", d)
		}
	}
	c := &countConfig{loads: make(chan struct{}, 10), errs: []error{errors.New("x"), errors.New("x"), errors.New("x"), nil}}
	r.Config = c
	b := r.loadOnce(context.Background(), 0)
	if b != 5*time.Second {
		t.Fatalf("first backoff %v", b)
	}
	b = r.loadOnce(context.Background(), b)
	if b != 10*time.Second || r.next(b) != b {
		t.Fatalf("doubling %v", b)
	}
	if b = r.loadOnce(context.Background(), 8*time.Minute); b != 10*time.Minute {
		t.Fatalf("capped at interval: %v", b)
	}
	if b = r.loadOnce(context.Background(), b); b != 0 {
		t.Fatalf("success resets: %v", b)
	}
	if NewReloader(nil, 0, 0).next(0) != 0 {
		t.Fatal("interval 0 waits for triggers only")
	}
}

func TestReloaderTimesOutLoad(t *testing.T) {
	src := &blockSource{}
	rl := NewReloadable(WithSource(src))
	r := NewReloader(rl, 0, 20*time.Millisecond)
	if b := r.loadOnce(context.Background(), 0); b == 0 {
		t.Fatal("a load past the timeout must fail and back off")
	}
}

type blockSource struct{}

func (blockSource) Name() string { return "block" }
func (blockSource) Fetch(ctx context.Context) ([]byte, string, error) {
	<-ctx.Done()
	return nil, "", ctx.Err()
}
