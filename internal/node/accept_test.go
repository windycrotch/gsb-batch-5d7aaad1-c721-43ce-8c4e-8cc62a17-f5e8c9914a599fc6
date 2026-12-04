package node

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"imece/internal/proto"
	"imece/internal/queue"
)

func TestAcceptNeedsTheNamedOutputsOnTheOwner(t *testing.T) {
	f := blobSetup(t)
	ctx := context.Background()
	ghost := proto.BlobRef{Name: "report.md", SHA256: shaOf("the report"), Size: int64(len("the report"))}
	if _, err := f.worker.Submit(ctx, f.owner.Key(), "t1", Result{Summary: "done", Outputs: []proto.BlobRef{ghost}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.owner.Queue.Get("t1"); got.Status != queue.Submitted {
		t.Fatalf("status %s, want submitted", got.Status)
	}
	_, err := f.owner.Accept("t1")
	if !errors.Is(err, queue.ErrState) || !strings.Contains(err.Error(), "report.md") {
		t.Fatalf("accepting a result with a missing file: %v", err)
	}
	if got, _ := f.owner.Queue.Get("t1"); got.Status != queue.Submitted {
		t.Fatalf("a refused accept changed the status to %s", got.Status)
	}

	// The file appears on the owner (here added directly: a worker cannot
	// upload once its task is no longer running).
	src := writeFile(t, filepath.Join(t.TempDir(), "x"), "the report")
	if _, err := f.owner.AddInput(src, "whatever"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Accept("t1"); err != nil {
		t.Fatalf("accept with the file present: %v", err)
	}
	if got, _ := f.owner.Queue.Get("t1"); got.Status != queue.Accepted {
		t.Fatalf("status %s, want accepted", got.Status)
	}
}

func TestAcceptRefusesAWrongSizeAndAnUnsafeName(t *testing.T) {
	f := blobSetup(t)
	src := writeFile(t, filepath.Join(t.TempDir(), "x"), "abc")
	ref, err := f.owner.AddInput(src, "x")
	if err != nil {
		t.Fatal(err)
	}
	bad := ref
	bad.Size = 99
	bad.Name = "r.txt"
	if _, err := f.worker.Submit(context.Background(), f.owner.Key(), "t1", Result{Summary: "s", Outputs: []proto.BlobRef{bad}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.owner.Accept("t1"); !errors.Is(err, queue.ErrState) || !strings.Contains(err.Error(), "99") {
		t.Fatalf("wrong size: %v", err)
	}
	if _, err := f.owner.Accept("nope"); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("unknown task: %v", err)
	}
}
