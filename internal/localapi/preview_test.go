package localapi

import "testing"

func TestKeepReport(t *testing.T) {
	lines := "imece-branch: imece/report-a\nimece-remote: https://example.com/r.git\nimece-base: tip"
	old := "Fix it.\n\n" + ReportSteps + "\n\n" + lines
	for repl, want := range map[string]string{
		"Fix it. Add a test.":                  "Fix it. Add a test.\n\n" + ReportSteps,
		"Fix it. Add a test.\n\n" + lines:      "Fix it. Add a test.\n\n" + ReportSteps + "\n\n" + lines,
		"Fix it.\n\n" + ReportSteps + "\nmore": "Fix it.\n\n" + ReportSteps + "\nmore",
		"":                                     ReportSteps,
	} {
		if got := keepReport(old, repl); got != want {
			t.Errorf("keepReport(%q) =\n%s\nwant\n%s", repl, got, want)
		}
	}
	if got := keepReport("Fix it.", "Other."); got != "Other." {
		t.Errorf("a text that had no steps got them: %q", got)
	}
	// With keepBase after it, the lines of the repository come back last.
	if got := keepBase(old, keepReport(old, "New.")); got != "New.\n\n"+ReportSteps+"\n\n"+lines {
		t.Errorf("keepBase(keepReport):\n%s", got)
	}
}

func TestPreviewType(t *testing.T) {
	for name, want := range map[string]string{
		"shots/menu.PNG": "image/png",
		"build.log":      "text/plain; charset=utf-8",
		"run.mp4":        "video/mp4",
		"report.pdf":     "application/pdf",
		"page.html":      "application/octet-stream", // never a page the browser runs
		"icon.svg":       "application/octet-stream", // an SVG can hold a script
		"script.js":      "application/octet-stream",
		"Game.apk":       "application/octet-stream",
		"no-extension":   "application/octet-stream",
	} {
		if got := previewType(name); got != want {
			t.Errorf("previewType(%q) = %q, want %q", name, got, want)
		}
	}
}
