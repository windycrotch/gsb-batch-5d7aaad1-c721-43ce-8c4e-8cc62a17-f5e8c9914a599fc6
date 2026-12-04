package router

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/guohuiyuan/go-music-api/service"
	"github.com/guohuiyuan/music-lib/model"
)

// rankingStub is a deterministic ranking provider used by the HTTP-level tests.
type rankingStub struct {
	catalog     func() ([]model.TopList, error)
	songs       func(string) ([]model.Song, error)
	hot         func(int) ([]model.Song, error)
	lastHotSeen *int
}

func (p *rankingStub) GetTopLists() ([]model.TopList, error) {
	if p.catalog == nil {
		return nil, nil
	}
	return p.catalog()
}

func (p *rankingStub) GetTopListSongs(id string) ([]model.Song, error) {
	if p.songs == nil {
		return nil, nil
	}
	return p.songs(id)
}

func (p *rankingStub) GetHotSongs(limit int) ([]model.Song, error) {
	if p.lastHotSeen != nil {
		*p.lastHotSeen = limit
	}
	if p.hot == nil {
		return nil, nil
	}
	return p.hot(limit)
}

func installRankingStubs(t *testing.T, builder func(source, cookie string) any) {
	t.Helper()
	restore := service.SetProviderBuilderForTesting(builder)
	t.Cleanup(restore)
	restoreCookies := service.SetCookiesForTesting(map[string]string{})
	t.Cleanup(restoreCookies)
}

func serveRanking(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	SetupRouter().ServeHTTP(recorder, request)
	return recorder
}

type rankingTopListsResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		TopLists []model.TopList `json:"toplists"`
		Sources  []struct {
			Source   string          `json:"source"`
			Name     string          `json:"name"`
			Status   string          `json:"status"`
			Failed   bool            `json:"failed"`
			TopLists []model.TopList `json:"toplists"`
			Error    string          `json:"error"`
		} `json:"sources"`
	} `json:"data"`
}

func TestTopListsEndpointDistinguishesSuccessfulAndFailedSources(t *testing.T) {
	installRankingStubs(t, func(source, cookie string) any {
		switch source {
		case "netease":
			return &rankingStub{catalog: func() ([]model.TopList, error) {
				return []model.TopList{{ID: "net-1", Name: "云音乐飙升榜", Source: "netease"}}, nil
			}}
		case "qq":
			return &rankingStub{catalog: func() ([]model.TopList, error) {
				return nil, errors.New("qq upstream unavailable")
			}}
		default:
			return nil
		}
	})

	recorder := serveRanking(t, "/api/v1/ranking/toplists?sources=netease&sources=qq")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	var response rankingTopListsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v; body = %s", err, recorder.Body.String())
	}
	if response.Code != http.StatusOK || response.Msg != "success" {
		t.Fatalf("unexpected envelope: %s", recorder.Body.String())
	}
	if len(response.Data.TopLists) != 1 || response.Data.TopLists[0].ID != "net-1" {
		t.Fatalf("aggregated toplists = %+v, want only the successful source's chart", response.Data.TopLists)
	}
	if len(response.Data.Sources) != 2 {
		t.Fatalf("sources = %+v, want 2 entries", response.Data.Sources)
	}

	bySource := map[string]int{}
	for i, source := range response.Data.Sources {
		bySource[source.Source] = i
	}

	ok := response.Data.Sources[bySource["netease"]]
	if ok.Failed || ok.Status != service.RankingStatusSuccess || ok.Error != "" {
		t.Fatalf("netease result = %+v, want success without error", ok)
	}
	if len(ok.TopLists) != 1 {
		t.Fatalf("netease result toplists = %+v", ok.TopLists)
	}

	failed := response.Data.Sources[bySource["qq"]]
	if !failed.Failed || failed.Status != service.RankingStatusFailed {
		t.Fatalf("qq result = %+v, want explicit failure marker", failed)
	}
	if failed.Error != "qq upstream unavailable" {
		t.Fatalf("qq error = %q, want reason preserved", failed.Error)
	}
	if len(failed.TopLists) != 0 {
		t.Fatalf("qq result must not carry charts: %+v", failed.TopLists)
	}
}

func TestTopListsCompatibilityRouteKeepsPayloadShape(t *testing.T) {
	installRankingStubs(t, func(source, cookie string) any {
		return &rankingStub{catalog: func() ([]model.TopList, error) {
			return []model.TopList{{ID: "chart", Name: "榜单"}}, nil
		}}
	})

	recorder := serveRanking(t, "/music/toplists?sources=netease")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response rankingTopListsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Data.TopLists) != 1 || response.Data.TopLists[0].Source != "netease" {
		t.Fatalf("compat toplists = %+v, want source filled in", response.Data.TopLists)
	}
}

func TestTopListSongsFailureSemantics(t *testing.T) {
	installRankingStubs(t, func(source, cookie string) any {
		switch source {
		case "netease":
			// Catalog aggregation fails for this source, but a direct single-chart
			// lookup must still succeed on its own terms.
			return &rankingStub{
				catalog: func() ([]model.TopList, error) {
					return nil, errors.New("catalog exploded")
				},
				songs: func(string) ([]model.Song, error) {
					return []model.Song{{ID: "song-1", Name: "song"}}, nil
				},
			}
		case "qq":
			return &rankingStub{songs: func(string) ([]model.Song, error) {
				return nil, errors.New("qq chart unavailable")
			}}
		default:
			return nil
		}
	})

	ok := serveRanking(t, "/api/v1/ranking/toplist?source=netease&toplist_id=1")
	if ok.Code != http.StatusOK {
		t.Fatalf("single chart status = %d, body = %s", ok.Code, ok.Body.String())
	}
	var okBody struct {
		Data struct {
			Source    string       `json:"source"`
			TopListID string       `json:"toplist_id"`
			Songs     []model.Song `json:"songs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(ok.Body.Bytes(), &okBody); err != nil {
		t.Fatalf("decode single chart: %v", err)
	}
	if okBody.Data.Source != "netease" || okBody.Data.TopListID != "1" || len(okBody.Data.Songs) != 1 {
		t.Fatalf("single chart payload = %s, want source/toplist_id/songs preserved", ok.Body.String())
	}

	// The catalog failure for the same source must not bleed into this endpoint:
	// it succeeded above, and it must still fail independently below.
	aggregate := serveRanking(t, "/api/v1/ranking/toplists?sources=netease")
	var aggregateBody rankingTopListsResponse
	if err := json.Unmarshal(aggregate.Body.Bytes(), &aggregateBody); err != nil {
		t.Fatalf("decode aggregate: %v", err)
	}
	if len(aggregateBody.Data.Sources) != 1 || !aggregateBody.Data.Sources[0].Failed {
		t.Fatalf("aggregate = %+v, want netease catalog failure isolated", aggregateBody.Data.Sources)
	}
	if len(aggregateBody.Data.TopLists) != 0 {
		t.Fatalf("aggregate toplists = %+v, want none", aggregateBody.Data.TopLists)
	}

	upstream := serveRanking(t, "/api/v1/ranking/toplist?source=qq&toplist_id=1")
	if upstream.Code != http.StatusBadGateway {
		t.Fatalf("upstream failure status = %d, want 502; body = %s", upstream.Code, upstream.Body.String())
	}

	unsupported := serveRanking(t, "/music/toplist_songs?source=unknown&toplist_id=1")
	if unsupported.Code != http.StatusBadRequest {
		t.Fatalf("unsupported source status = %d, want 400; body = %s", unsupported.Code, unsupported.Body.String())
	}
}

func TestHotSongsLimitClampAndValidation(t *testing.T) {
	var seenLimit int
	installRankingStubs(t, func(source, cookie string) any {
		if source != "netease" {
			return nil
		}
		return &rankingStub{
			lastHotSeen: &seenLimit,
			hot: func(limit int) ([]model.Song, error) {
				return []model.Song{{ID: "hot", Name: "hot"}}, nil
			},
		}
	})

	cases := []struct {
		query string
		want  int
	}{
		{"", 50},
		{"&limit=20", 20},
		{"&limit=900", 500},
		{"&limit=abc", 50},
		{"&limit=0", 50},
		{"&limit=-5", 50},
	}
	for _, tc := range cases {
		recorder := serveRanking(t, "/api/v1/ranking/hot?source=netease"+tc.query)
		if recorder.Code != http.StatusOK {
			t.Fatalf("limit query %q status = %d, body = %s", tc.query, recorder.Code, recorder.Body.String())
		}
		if seenLimit != tc.want {
			t.Fatalf("limit query %q reached provider with %d, want %d", tc.query, seenLimit, tc.want)
		}
		var body struct {
			Data struct {
				Source string       `json:"source"`
				Limit  int          `json:"limit"`
				Songs  []model.Song `json:"songs"`
			} `json:"data"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode hot songs: %v", err)
		}
		if body.Data.Source != "netease" || body.Data.Limit != tc.want || len(body.Data.Songs) != 1 {
			t.Fatalf("hot payload for %q = %s, want source/limit/songs preserved", tc.query, recorder.Body.String())
		}
	}

	// Unsupported source and upstream failure keep their 400/502 semantics.
	bad := serveRanking(t, "/music/hot_songs?source=unknown")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("unsupported hot source status = %d, want 400", bad.Code)
	}
}

func TestHotSongsUpstreamFailureIsBadGateway(t *testing.T) {
	installRankingStubs(t, func(source, cookie string) any {
		return &rankingStub{hot: func(int) ([]model.Song, error) {
			return nil, errors.New("hot chart unavailable")
		}}
	})
	recorder := serveRanking(t, "/api/v1/ranking/hot?source=netease")
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body = %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "hot chart unavailable") {
		t.Fatalf("body = %s, want upstream error surfaced", recorder.Body.String())
	}
}
