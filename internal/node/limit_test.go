package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"imece/internal/p2p"
	"imece/internal/proto"
)

func TestAMemberThatFloodsIsToldToWait(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	ctx := context.Background()
	// A member that knows only the owner: nothing else of it calls the owner
	// in the background while it is counted.
	worker := nw.node("worker", nw.secret)
	if err := worker.Reach(ctx, owner.AddrInfo()); err != nil {
		t.Fatal(err)
	}
	owner.peerLim.Store(newLimiter(nw.clock.now, 1, 3))

	var remote *RemoteError
	for i := 0; i < 3; i++ {
		if err := worker.call(ctx, owner.Key(), http.MethodPost, "/v1/claim", proto.ClaimRequest{}, nil); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if err := worker.call(ctx, owner.Key(), http.MethodPost, "/v1/claim", proto.ClaimRequest{}, nil); !errors.As(err, &remote) || remote.Status != http.StatusTooManyRequests {
		t.Fatalf("the fourth call at once: %v, want 429", err)
	}
	// Other members have their own allowance.
	other := nw.node("other", nw.secret)
	if err := other.Reach(ctx, owner.AddrInfo()); err != nil {
		t.Fatal(err)
	}
	if err := other.call(ctx, owner.Key(), http.MethodPost, "/v1/claim", proto.ClaimRequest{}, nil); err != nil {
		t.Fatalf("another member: %v", err)
	}
	nw.clock.add(2 * time.Second)
	if err := worker.call(ctx, owner.Key(), http.MethodPost, "/v1/claim", proto.ClaimRequest{}, nil); err != nil {
		t.Fatalf("after waiting: %v", err)
	}
}

// Failed handshakes are limited per address: a node that guesses at the
// secret, or floods with bad proofs, is told to wait, and so is everyone
// else behind that address until it refills.
func TestFailedHandshakesAreLimitedPerAddress(t *testing.T) {
	nw := newNetwork(t)
	owner := nw.join("owner")
	owner.authLim.Store(newLimiter(nw.clock.now, 1.0/60, 2))
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		other, _ := p2p.NewSecret()
		guesser := nw.node(fmt.Sprintf("guesser%d", i), other)
		if err := guesser.Reach(ctx, owner.AddrInfo()); !errors.Is(err, p2p.ErrNotMember) {
			t.Fatalf("a wrong secret %d: %v", i, err)
		}
	}
	late := nw.node("late", nw.secret)
	if err := late.Reach(ctx, owner.AddrInfo()); err == nil {
		t.Fatal("after two failed handshakes from this address, a third was answered")
	}
	nw.clock.add(time.Minute)
	if err := late.Reach(ctx, owner.AddrInfo()); err != nil {
		t.Fatalf("a member after the wait: %v", err)
	}
}

func TestLimiterRefillsAndSaysHowLongToWait(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLimiter(func() time.Time { return now }, 2, 2)
	l.take("a")
	l.take("a")
	ok, wait := l.take("a")
	if ok || wait != 500*time.Millisecond {
		t.Fatalf("empty bucket: %v %v", ok, wait)
	}
	now = now.Add(time.Second)
	if ok, _ := l.take("a"); !ok {
		t.Fatal("no refill")
	}
	rec := httptest.NewRecorder()
	tooMany(rec, 1500*time.Millisecond)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("answer: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}

	l.maxKeys = 3
	for _, k := range []string{"b", "c", "d", "e"} {
		l.take(k)
	}
	if len(l.buckets) > 3 {
		t.Fatalf("%d buckets kept, the cap is 3", len(l.buckets))
	}
}
