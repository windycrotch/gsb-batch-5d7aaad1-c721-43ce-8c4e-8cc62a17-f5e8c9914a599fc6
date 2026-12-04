package dnsfwd

import (
	"context"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// rfc GHA-020: what a runner waits for, by where the answer came from.
func TestQueryDurationBySource(t *testing.T) {
	down := false
	ex := &fakeEx{script: func(string, dnsmessage.Question, int) (*dnsmessage.Message, error) {
		if down {
			return nil, errDropped
		}
		return nil, nil
	}}
	r, clk := newTestResolver(t, ex)
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA) // upstream
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA) // cache
	clk.add(time.Hour)
	down = true
	ask(t, r, runnerIP, "dual.example.", dnsmessage.TypeA)  // stale
	ask(t, r, runnerIP, "never.example.", dnsmessage.TypeA) // error (SERVFAIL)
	s := r.Stats().Snapshot()
	got := map[string]int64{}
	for _, d := range s.Profiles[0].Durations {
		got[d.Source] = d.Count
	}
	for src, want := range map[string]int64{SourceCache: 1, SourceUpstream: 1, SourceStale: 1, SourceError: 1} {
		if got[src] != want {
			t.Errorf("source %s: %d, want %d (%v)", src, got[src], want, got)
		}
	}
	for _, d := range s.Profiles[0].Durations {
		if len(d.Buckets) != len(QueryBuckets) {
			t.Fatalf("buckets %v", d.Buckets)
		}
	}
}

func TestProtocolDropsTruncationEvictions(t *testing.T) {
	r, _ := newTestResolver(t, &fakeEx{})
	_ = r.Handle(context.Background(), runnerIP, clientQuery(t, "dual.example.", dnsmessage.TypeA, 0), false) // TCP
	r.Stats().Dropped(DropOverload)
	_ = r.Handle(context.Background(), runnerIP, []byte{0x42, 0x42, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0}, true) // malformed
	s := r.Stats().Snapshot()
	if s.TCPQueries != 1 || s.Dropped[DropOverload] != 1 || s.Dropped[DropMalformed] != 1 {
		t.Fatalf("tcp %d dropped %v", s.TCPQueries, s.Dropped)
	}
	// LRU evictions of unexpired entries
	c := newCache(CacheConfig{MaxEntries: 1, MaxTTL: time.Hour}, time.Now)
	st := NewStats()
	c.onEvict = st.evicted
	a := answerOf(zone(dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}))
	c.store(key{name: "a."}, a)
	c.store(key{name: "b."}, a)
	if st.Snapshot().CacheEvictions != 1 {
		t.Fatal("eviction not counted")
	}
}

func TestTruncatedCounted(t *testing.T) {
	big := &fakeEx{script: func(_ string, q dnsmessage.Question, _ int) (*dnsmessage.Message, error) {
		m := zone(dnsmessage.Question{Name: dnsmessage.MustNewName("dual.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		m.Questions = []dnsmessage.Question{q}
		for i := 0; i < 60; i++ {
			x := m.Answers[0]
			x.Header.Name = q.Name
			x.Body = &dnsmessage.AResource{A: [4]byte{192, 0, 2, byte(i)}}
			m.Answers = append(m.Answers, x)
		}
		return m, nil
	}}
	r, _ := newTestResolver(t, big)
	_ = r.Handle(context.Background(), runnerIP, clientQuery(t, "many.example.", dnsmessage.TypeA, 0), true)
	if r.Stats().Snapshot().Truncated != 1 {
		t.Fatal("truncated reply not counted")
	}
}

func TestUpstreamSetListeningInflight(t *testing.T) {
	st := NewStats()
	st.SetUpstreams([]string{"a:53", "b:53"})
	st.UpstreamsChanged([]string{"c:53"})
	st.SetListening("10.213.0.1:53")
	st.inflight.Add(2)
	s := st.Snapshot()
	if len(s.UpstreamSet) != 1 || s.UpstreamSet[0] != "c:53" || s.UpstreamChanges != 1 || s.Listening != "10.213.0.1:53" ||
		s.UpstreamInflight != 2 || s.StartTime <= 0 {
		t.Fatalf("%+v", s)
	}
}
