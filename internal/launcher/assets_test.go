package launcher

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

func pageFS(t *testing.T) fs.FS {
	t.Helper()
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// Text from other nodes must only ever reach the page as text. These are the
// ways to turn a string into markup or code; none may appear in either script
// (comments included, so nobody has to judge a mention). The dashboard shares
// the launcher's token, which can show the network secret: this is the guard.
func TestScriptsNeverBuildMarkupOrCodeFromStrings(t *testing.T) {
	for _, name := range []string{"app.js", "dashboard.js", "agent.js"} {
		checkScript(t, name)
	}
}

func checkScript(t *testing.T, name string) {
	js, err := fs.ReadFile(pageFS(t), name)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setTimeout(\"", "createContextualFragment"} {
		if strings.Contains(string(js), bad) {
			t.Errorf("%s contains %q", name, bad)
		}
	}
}

func TestShellsHaveNoInlineScriptOrHandlers(t *testing.T) {
	for _, name := range []string{"index.html", "dashboard.html", "agent.html"} {
		checkShell(t, name)
	}
}

func checkShell(t *testing.T, name string) {
	html, err := fs.ReadFile(pageFS(t), name)
	if err != nil {
		t.Fatal(err)
	}
	s := string(html)
	for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(s, -1) {
		if !strings.Contains(tag, "src=") {
			t.Errorf("%s has an inline script: %s", name, tag)
		}
	}
	if regexp.MustCompile(`(?s)<script[^>]*>\s*[^<\s]`).MatchString(s) {
		t.Errorf("%s: a script element has content", name)
	}
	if regexp.MustCompile(`(?i)\son[a-z]+\s*=`).MatchString(s) || strings.Contains(s, "style=") {
		t.Errorf("%s has an inline handler or style", name)
	}
}
