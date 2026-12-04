package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"imece/internal/blob"
	"imece/internal/proto"
)

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func shaOf(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// blobCall sends one raw request to a node's blob endpoint as the caller.
func blobCall(t *testing.T, from, to *live, method, sha, body string, header map[string]string) (int, string) {
	t.Helper()
	resp, err := from.do(to.Key(), func(base string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(context.Background(), method, base+"/v1/blob/"+sha, strings.NewReader(body))
		for k, v := range header {
			req.Header.Set(k, v)
		}
		return req, err
	})
	if err != nil {
		var remote *RemoteError
		if errors.As(err, &remote) {
			return remote.Status, remote.Msg
		}
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

type blobFixture struct {
	owner, worker, other *live
	input                proto.BlobRef
}

func blobSetup(t *testing.T) blobFixture {
	t.Helper()
	nw := newNetwork(t)
	f := blobFixture{owner: nw.join("owner")}
	f.worker = nw.join("worker", f.owner)
	f.other = nw.join("other", f.owner, f.worker)
	in := writeFile(t, filepath.Join(t.TempDir(), "spec.md"), "the specification, line one\nline two\n")
	var err error
	if f.input, err = f.owner.AddInput(in, "docs/spec.md"); err != nil {
		t.Fatal(err)
	}
	post(t, f.owner, proto.TaskSpec{ID: "t1", Title: "use the input", Inputs: []proto.BlobRef{f.input}})
	if j := next(t, f.worker); j == nil || j.Grant.Task.ID != "t1" {
		t.Fatalf("job: %+v", j)
	}
	return f
}

func TestAHolderFetchesInputsAndPushesOutputsThatTheOwnerExports(t *testing.T) {
	f := blobSetup(t)
	ctx := context.Background()
	dir, err := f.worker.FetchInputs(ctx, f.owner.Key(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(f.worker.WorkDir(f.owner.Key(), "t1"), "inputs"); dir != want {
		t.Fatalf("dir %s, want %s", dir, want)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "docs", "spec.md")); string(got) != "the specification, line one\nline two\n" {
		t.Fatalf("input content %q", got)
	}
	if _, err := f.worker.FetchInputs(ctx, f.owner.Key(), "t1"); err != nil {
		t.Fatalf("fetching again: %v", err)
	}

	out := writeFile(t, filepath.Join(t.TempDir(), "r.json"), `{"ok":true}`)
	refs, err := f.worker.PushOutputs(ctx, f.owner.Key(), "t1", map[string]string{"results/report.json": out})
	if err != nil || len(refs) != 1 || refs[0].SHA256 != shaOf(`{"ok":true}`) || refs[0].Name != "results/report.json" {
		t.Fatalf("push: %+v %v", refs, err)
	}
	if _, err := f.worker.PushOutputs(ctx, f.owner.Key(), "t1", map[string]string{"results/report.json": out}); err != nil {
		t.Fatalf("pushing the same file again must be fine: %v", err)
	}
	if _, err := f.worker.Submit(ctx, f.owner.Key(), "t1", Result{Summary: "done", Outputs: refs}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	files, err := f.owner.ExportOutputs("t1", dest)
	if err != nil || len(files) != 1 {
		t.Fatalf("export: %v %v", files, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "results", "report.json")); string(got) != `{"ok":true}` {
		t.Fatalf("exported %q", got)
	}
	if _, err := f.owner.ExportOutputs("t1", dest); err == nil {
		t.Fatal("export overwrote an existing file")
	}
	file, err := f.owner.OpenOutput("t1", refs[0].SHA256)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err := f.owner.OpenOutput("t1", f.input.SHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("an input is not an output: %v", err)
	}
	// The task is submitted: the worker no longer holds it, so it may not read.
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodGet, f.input.SHA256, "", nil); st != http.StatusNotFound {
		t.Fatalf("GET after submitting: %d", st)
	}
}

func TestOnlyTheHolderMayUseTheBlobEndpoints(t *testing.T) {
	f := blobSetup(t)
	missing := shaOf("nothing like this is stored")
	stIn, bodyIn := blobCall(t, f.other, f.owner, http.MethodGet, f.input.SHA256, "", nil)
	stNone, bodyNone := blobCall(t, f.other, f.owner, http.MethodGet, missing, "", nil)
	if stIn != http.StatusNotFound || stNone != http.StatusNotFound || bodyIn != bodyNone {
		t.Fatalf("a non-holder must see one 404 for stored and missing blobs: %d %q / %d %q", stIn, bodyIn, stNone, bodyNone)
	}
	if st, _ := blobCall(t, f.other, f.owner, http.MethodPut, shaOf("x"), "x", nil); st != http.StatusForbidden {
		t.Fatalf("PUT by a non-holder: %d", st)
	}
	if f.owner.blobs.Has(shaOf("x")) {
		t.Fatal("a refused PUT stored the blob")
	}
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodGet, missing, "", nil); st != http.StatusNotFound {
		t.Fatalf("a holder asking for a blob that is not an input: %d", st)
	}
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodGet, "not-hex", "", nil); st != http.StatusNotFound {
		t.Fatalf("GET with a malformed hash: %d", st)
	}
}

func TestBlobPutChecksHashAndSize(t *testing.T) {
	f := blobSetup(t)
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodPut, shaOf("right"), "wrong", nil); st != http.StatusBadRequest {
		t.Fatalf("a body that does not hash to the path: %d", st)
	}
	if f.owner.blobs.Has(shaOf("right")) || f.owner.blobs.Has(shaOf("wrong")) {
		t.Fatal("a mismatching body was stored")
	}
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodPut, "xyz", "x", nil); st != http.StatusBadRequest {
		t.Fatalf("a malformed hash: %d", st)
	}
	f.owner.maxBlob.Store(8)
	big := "0123456789"
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodPut, shaOf(big), big, nil); st != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversize body: %d", st)
	}
	if f.owner.blobs.Has(shaOf(big)) {
		t.Fatal("an oversize body was stored")
	}
	if st, _ := blobCall(t, f.worker, f.owner, http.MethodPut, shaOf("small"), "small", nil); st != http.StatusOK {
		t.Fatalf("a body within the cap: %d", st)
	}
	f.worker.maxBlob.Store(8)
	p := writeFile(t, filepath.Join(t.TempDir(), "big"), big)
	if _, err := f.worker.PushOutputs(context.Background(), f.owner.Key(), "t1", map[string]string{"big": p}); !errors.Is(err, blob.ErrTooLarge) {
		t.Fatalf("the worker pushed past the cap: %v", err)
	}
}

func TestBlobGetSupportsRanges(t *testing.T) {
	f := blobSetup(t)
	st, body := blobCall(t, f.worker, f.owner, http.MethodGet, f.input.SHA256, "", map[string]string{"Range": "bytes=4-16"})
	if st != http.StatusPartialContent || body != "specification" {
		t.Fatalf("range: %d %q", st, body)
	}
}

func TestAWorkerRefusesCorruptOrUnsafeInputs(t *testing.T) {
	f := blobSetup(t)
	// Corrupt the owner's stored copy: the worker must notice.
	p, _ := f.owner.blobs.Open(f.input.SHA256)
	path := p.Name()
	p.Close()
	if err := os.WriteFile(path, []byte("the specification, line ONE\nline two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.FetchInputs(context.Background(), f.owner.Key(), "t1"); !errors.Is(err, blob.ErrMismatch) {
		t.Fatalf("corrupt input: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.worker.WorkDir(f.owner.Key(), "t1"), "inputs", "docs", "spec.md")); err == nil {
		t.Fatal("a corrupt input was kept")
	}
	if _, err := f.owner.AddInput(path, "../up.txt"); !errors.Is(err, blob.ErrBadName) {
		t.Fatalf("AddInput with an unsafe name: %v", err)
	}
}

// sendOutputs makes the worker hand in a result whose names are as given.
func sendOutputs(t *testing.T, f blobFixture, outs []proto.BlobRef) {
	t.Helper()
	if _, err := f.worker.Submit(context.Background(), f.owner.Key(), "t1", Result{Summary: "x", Outputs: outs}); err != nil {
		t.Fatal(err)
	}
}

func TestExportOutputsNeverWritesOutsideItsDirectory(t *testing.T) {
	f := blobSetup(t)
	p := writeFile(t, filepath.Join(t.TempDir(), "a"), "payload")
	refs, err := f.worker.PushOutputs(context.Background(), f.owner.Key(), "t1", map[string]string{"ok.txt": p})
	if err != nil {
		t.Fatal(err)
	}
	evil := refs[0]
	evil.Name = "../evil.txt"
	sendOutputs(t, f, []proto.BlobRef{evil})
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	if _, err := f.owner.ExportOutputs("t1", dest); !errors.Is(err, blob.ErrBadName) {
		t.Fatalf("traversal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "evil.txt")); err == nil {
		t.Fatal("a file was written outside the destination")
	}
}

func TestExportOutputsRefusesALinkThatLeadsOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	f := blobSetup(t)
	p := writeFile(t, filepath.Join(t.TempDir(), "a"), "payload")
	refs, err := f.worker.PushOutputs(context.Background(), f.owner.Key(), "t1", map[string]string{"sub/ok.txt": p})
	if err != nil {
		t.Fatal(err)
	}
	sendOutputs(t, f, refs)
	base := t.TempDir()
	dest, outside := filepath.Join(base, "dest"), filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dest, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.ExportOutputs("t1", dest); !errors.Is(err, blob.ErrBadName) {
		t.Fatalf("link: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote through the link: %v", entries)
	}
}

// A worker that lost its task while it was down (its lease ran out, or the
// owner cancelled it) gets a 404 for the inputs. FetchInputs asks the owner,
// and the job is lost, not an input error that the agent tries again.
func TestFetchingTheInputsOfALostTaskMarksTheJobLost(t *testing.T) {
	f := blobSetup(t)
	if err := f.owner.Queue.Cancel("t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.worker.FetchInputs(context.Background(), f.owner.Key(), "t1"); !errors.Is(err, ErrLost) {
		t.Fatalf("FetchInputs: %v, want ErrLost", err)
	}
	jobs, err := f.worker.Jobs()
	if err != nil || len(jobs) != 1 || jobs[0].Status != JobLost {
		t.Fatalf("jobs: %+v %v", jobs, err)
	}
}
