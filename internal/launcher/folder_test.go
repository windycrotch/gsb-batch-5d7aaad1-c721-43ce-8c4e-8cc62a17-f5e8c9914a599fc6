package launcher

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanDir(t *testing.T) {
	for _, bad := range []string{"", "  ", "relative/dir"} {
		if _, err := cleanDir(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if got, err := cleanDir("~/imece/work/"); err != nil || !filepath.IsAbs(got) || strings.Contains(got, "~") {
		t.Errorf("~ not expanded: %q %v", got, err)
	}
}

func TestMergeDirsKeepsFirstAndCaps(t *testing.T) {
	got := mergeDirs("/a", "", "/b", "/a")
	if len(got) != 2 || got[0] != "/a" || got[1] != "/b" {
		t.Fatalf("got %v", got)
	}
	var many []string
	for i := 0; i < maxRecent+4; i++ {
		many = append(many, "/d"+string(rune('a'+i)))
	}
	if n := len(mergeDirs(many...)); n != maxRecent {
		t.Fatalf("kept %d", n)
	}
}

// The page can point at another folder while no node runs; the folder is
// remembered, and a node running here blocks the change.
func TestChooseFolder(t *testing.T) {
	first, second := t.TempDir(), filepath.Join(t.TempDir(), "other")
	s, err := New(Options{Dir: first, RecentFile: filepath.Join(t.TempDir(), "recent.json"), Run: fakeRun(first, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.ln.Close()
	post := func(dir string) int {
		req := httptest.NewRequest(http.MethodPost, Prefix+"/dir", strings.NewReader(`{"dir":"`+dir+`"}`))
		w := httptest.NewRecorder()
		s.handleDir(w, req)
		return w.Code
	}
	if code := post(second); code != http.StatusOK {
		t.Fatalf("choose: %d", code)
	}
	st := s.state()
	if st.Dir != second || st.Configured || len(st.Recent) < 2 || st.Recent[0] != second {
		t.Fatalf("state: %+v", st)
	}
	if code := post("relative"); code != http.StatusBadRequest {
		t.Fatalf("relative path: %d", code)
	}
}
