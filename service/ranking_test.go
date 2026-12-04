package service

import (
	"errors"
	"sync"
	"testing"

	"github.com/guohuiyuan/music-lib/model"
)

// stubRankingProvider implements both TopListProvider and HotSongProvider so
// the same stub can serve catalog, chart-song and hot-song factory calls.
type stubRankingProvider struct {
	cookie   string
	topLists func() ([]model.TopList, error)
	songs    func(string) ([]model.Song, error)
	hot      func(int) ([]model.Song, error)
}

func (p *stubRankingProvider) GetTopLists() ([]model.TopList, error) {
	if p.topLists == nil {
		return nil, nil
	}
	return p.topLists()
}

func (p *stubRankingProvider) GetTopListSongs(id string) ([]model.Song, error) {
	if p.songs == nil {
		return nil, nil
	}
	return p.songs(id)
}

func (p *stubRankingProvider) GetHotSongs(limit int) ([]model.Song, error) {
	if p.hot == nil {
		return nil, nil
	}
	return p.hot(limit)
}

func withStubBuilder(t *testing.T, builder func(source, cookie string) any) {
	t.Helper()
	restore := SetProviderBuilderForTesting(builder)
	t.Cleanup(restore)
}

func TestCredentialSnapshotIsolatedFromHotUpdate(t *testing.T) {
	restoreCookies := SetCookiesForTesting(map[string]string{"netease": "cookie-v1"})
	t.Cleanup(restoreCookies)

	snapshot := Snapshot()
	CM.SetAll(map[string]string{"netease": "cookie-v2"})

	if got := snapshot.Get("netease"); got != "cookie-v1" {
		t.Fatalf("snapshot cookie = %q, want the pre-update value %q", got, "cookie-v1")
	}
	if got := Snapshot().Get("netease"); got != "cookie-v2" {
		t.Fatalf("fresh snapshot cookie = %q, want the post-update value %q", got, "cookie-v2")
	}
	// Mutating the manager after the snapshot must not mutate the snapshot.
	CM.SetAll(map[string]string{"netease": "cookie-v3"})
	if got := snapshot.Get("netease"); got != "cookie-v1" {
		t.Fatalf("snapshot leaked a later update: cookie = %q, want %q", got, "cookie-v1")
	}
}

func TestCollectTopListsUsesSingleCredentialSnapshotUnderHotUpdate(t *testing.T) {
	restoreCookies := SetCookiesForTesting(map[string]string{"netease": "v1", "qq": "v1"})
	t.Cleanup(restoreCookies)

	var mu sync.Mutex
	seen := make(map[string][]string)
	gate := make(chan struct{})
	entered := make(chan struct{})
	var enterOnce sync.Once

	withStubBuilder(t, func(source, cookie string) any {
		mu.Lock()
		seen[source] = append(seen[source], cookie)
		mu.Unlock()
		provider := &stubRankingProvider{cookie: cookie}
		provider.topLists = func() ([]model.TopList, error) {
			if source == "qq" {
				enterOnce.Do(func() { close(entered) })
				<-gate
			}
			return []model.TopList{{ID: source + "_chart", Name: source}}, nil
		}
		return provider
	})

	first := Snapshot()
	firstDone := make(chan []RankingSourceResult, 1)
	go func() {
		firstDone <- CollectTopLists(first, []string{"netease", "qq"})
	}()

	// Hold the second source in flight, then hot-update the cookie store.
	<-entered
	CM.SetAll(map[string]string{"netease": "v2", "qq": "v2"})
	close(gate)

	results := <-firstDone
	mu.Lock()
	captured := append([]string(nil), seen["netease"]...)
	captured = append(captured, seen["qq"]...)
	mu.Unlock()
	for _, cookie := range captured {
		if cookie != "v1" {
			t.Fatalf("in-flight request used %q, want the pre-update snapshot %q", cookie, "v1")
		}
	}
	for _, result := range results {
		if result.Failed {
			t.Fatalf("source %q unexpectedly failed: %s", result.Source, result.Error)
		}
	}

	// A request started after the hot update must use the new credentials.
	second := CollectTopLists(Snapshot(), []string{"netease", "qq"})
	if len(second) != 2 || second[0].Failed || second[1].Failed {
		t.Fatalf("post-update aggregation failed: %+v", second)
	}
	mu.Lock()
	latestNetease := seen["netease"][len(seen["netease"])-1]
	latestQQ := seen["qq"][len(seen["qq"])-1]
	mu.Unlock()
	for source, cookie := range map[string]string{"netease": latestNetease, "qq": latestQQ} {
		if cookie != "v2" {
			t.Fatalf("post-update request for %q used %q, want %q", source, cookie, "v2")
		}
	}
}

func TestCollectTopListsReportsPartialFailures(t *testing.T) {
	withStubBuilder(t, func(source, cookie string) any {
		switch source {
		case "netease":
			return &stubRankingProvider{topLists: func() ([]model.TopList, error) {
				return []model.TopList{{ID: "netease-chart", Name: "网易云榜单", Source: "netease"}}, nil
			}}
		case "qq":
			return &stubRankingProvider{topLists: func() ([]model.TopList, error) {
				return nil, errors.New("qq upstream timeout")
			}}
		case "migu":
			// A source that legitimately exposes no charts is a success, not a failure.
			return &stubRankingProvider{}
		default:
			return nil
		}
	})

	results := CollectTopLists(Snapshot(), []string{"netease", "qq", "migu", "unknown"})
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}

	bySource := make(map[string]RankingSourceResult, len(results))
	for _, result := range results {
		bySource[result.Source] = result
	}

	netease := bySource["netease"]
	if netease.Failed || netease.Status != RankingStatusSuccess {
		t.Fatalf("netease = %+v, want success", netease)
	}
	if len(netease.TopLists) != 1 || netease.TopLists[0].Source != "netease" {
		t.Fatalf("netease charts = %+v, want its own chart", netease.TopLists)
	}

	qq := bySource["qq"]
	if !qq.Failed || qq.Status != RankingStatusFailed {
		t.Fatalf("qq = %+v, want failed", qq)
	}
	if qq.Error != "qq upstream timeout" {
		t.Fatalf("qq error = %q, want upstream error preserved", qq.Error)
	}
	if len(qq.TopLists) != 0 {
		t.Fatalf("qq charts = %+v, want none on failure", qq.TopLists)
	}

	migu := bySource["migu"]
	if migu.Failed || migu.Status != RankingStatusSuccess {
		t.Fatalf("empty chart source = %+v, want success", migu)
	}
	if migu.Error != "" {
		t.Fatalf("empty chart source error = %q, want empty", migu.Error)
	}
	if migu.TopLists == nil {
		// nil is tolerated but must serialize as an omitted/empty list rather than
		// leaking anything from other sources.
		if len(migu.TopLists) != 0 {
			t.Fatalf("migu charts leaked data: %+v", migu.TopLists)
		}
	}

	unknown := bySource["unknown"]
	if !unknown.Failed || unknown.Error != "unsupported source" {
		t.Fatalf("unknown source = %+v, want unsupported failure", unknown)
	}

	flat := FilterTopLists(results)
	if len(flat) != 1 || flat[0].ID != "netease-chart" {
		t.Fatalf("flattened charts = %+v, want only the successful source", flat)
	}
}

func TestCollectTopListsIsolatesProviderPanics(t *testing.T) {
	withStubBuilder(t, func(source, cookie string) any {
		if source == "qq" {
			return &stubRankingProvider{topLists: func() ([]model.TopList, error) {
				panic("boom")
			}}
		}
		return &stubRankingProvider{topLists: func() ([]model.TopList, error) {
			return []model.TopList{{ID: "ok", Name: "ok"}}, nil
		}}
	})

	results := CollectTopLists(Snapshot(), []string{"netease", "qq"})
	if results[0].Failed {
		t.Fatalf("netease should survive a panic in another source: %+v", results[0])
	}
	if !results[1].Failed || results[1].Error == "" {
		t.Fatalf("panicking source = %+v, want a failure with a reason", results[1])
	}
}

func TestRankingFactoriesFollowSnapshotInsteadOfLiveCookies(t *testing.T) {
	restoreCookies := SetCookiesForTesting(map[string]string{"netease": "old"})
	t.Cleanup(restoreCookies)

	var mu sync.Mutex
	var cookies []string
	withStubBuilder(t, func(source, cookie string) any {
		mu.Lock()
		cookies = append(cookies, cookie)
		mu.Unlock()
		return &stubRankingProvider{}
	})

	stale := Snapshot()
	CM.SetAll(map[string]string{"netease": "new"})

	if fn := GetTopListsFuncWithSnapshot(stale, "netease"); fn == nil {
		t.Fatal("expected a top-list function")
	}
	if fn := GetTopListSongsFuncWithSnapshot(stale, "netease"); fn == nil {
		t.Fatal("expected a top-list songs function")
	}
	if fn := GetHotSongsFuncWithSnapshot(stale, "netease"); fn == nil {
		t.Fatal("expected a hot-song function")
	}
	if fn := GetHotSongsFuncWithSnapshot(Snapshot(), "netease"); fn == nil {
		t.Fatal("expected a hot-song function")
	}
	if fn := GetTopListsFuncWithSnapshot(nil, "netease"); fn == nil {
		t.Fatal("nil snapshot should fall back to empty credentials, not drop the provider")
	}

	mu.Lock()
	got := append([]string(nil), cookies...)
	mu.Unlock()
	want := []string{"old", "old", "old", "new", ""}
	if len(got) != len(want) {
		t.Fatalf("provider constructions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("provider constructions = %v, want %v", got, want)
		}
	}
}
