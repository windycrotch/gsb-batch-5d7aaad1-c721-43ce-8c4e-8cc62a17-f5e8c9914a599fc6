package node

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/queue"
)

// AddInput stores a local file in this node's blob store so a task can list
// the returned reference in its inputs. name is the path the worker sees under
// its inputs directory ("" uses the file's base name); it must pass
// blob.ValidName.
func (n *Node) AddInput(path, name string) (proto.BlobRef, error) {
	ref, err := n.addFile(path)
	if err != nil {
		return ref, err
	}
	if name != "" {
		ref.Name = name
	}
	return ref, blob.ValidName(ref.Name)
}

// AddInputFrom stores the bytes of r as an input named name, as AddInput does
// for a local file: for a client that has the bytes but no path (the
// dashboard's upload).
func (n *Node) AddInputFrom(r io.Reader, name string) (proto.BlobRef, error) {
	if err := blob.ValidName(name); err != nil {
		return proto.BlobRef{}, err
	}
	sha, size, err := n.blobs.Put(r, "", n.maxBlob.Load())
	if err != nil {
		return proto.BlobRef{}, err
	}
	return proto.BlobRef{Name: name, SHA256: sha, Size: size}, nil
}

func (n *Node) addFile(path string) (proto.BlobRef, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return proto.BlobRef{}, err
	}
	if fi.Size() > n.maxBlob.Load() {
		return proto.BlobRef{}, fmt.Errorf("%w: %s is %d bytes, the limit is %d", blob.ErrTooLarge, path, fi.Size(), n.maxBlob.Load())
	}
	return n.blobs.AddFile(path)
}

// submittedOutputs returns the outputs of the task's current submission.
func (n *Node) submittedOutputs(taskID string) ([]proto.BlobRef, error) {
	t, err := n.Queue.Get(taskID)
	if err != nil {
		return nil, err
	}
	if t.Submission == nil {
		return nil, fmt.Errorf("%w: task %s has no submission", queue.ErrState, taskID)
	}
	var s proto.Submission
	if err := t.Submission.Open(proto.TypeSubmission, &s); err != nil {
		return nil, err
	}
	return s.Outputs, nil
}

// OpenOutput opens one output file of the task's current submission. The
// caller closes it.
func (n *Node) OpenOutput(taskID, sha string) (*os.File, error) {
	outs, err := n.submittedOutputs(taskID)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(outs, func(r proto.BlobRef) bool { return r.SHA256 == sha }) {
		return nil, blob.ErrNotFound
	}
	return n.blobs.Open(sha)
}

// ExportOutputs copies the outputs of the task's current submission into
// destDir under their names and returns the written paths. A name that is
// unsafe or a blob missing from the store is an error before anything is
// written; a file that already exists is an error and is left untouched. Files are never created outside destDir
// (a symbolic link inside it that points elsewhere is refused).
func (n *Node) ExportOutputs(taskID, destDir string) ([]string, error) {
	outs, err := n.submittedOutputs(taskID)
	if err != nil {
		return nil, err
	}
	if err := blob.ValidNames(outs); err != nil {
		return nil, err
	}
	for _, o := range outs {
		if size, err := n.blobs.Stat(o.SHA256); err != nil || size != o.Size {
			return nil, fmt.Errorf("node: output %q of %s is not in the store (%v)", o.Name, taskID, err)
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return nil, err
	}
	written := []string{}
	for _, o := range outs {
		p, err := n.exportOne(root, o)
		if err != nil {
			return written, err
		}
		written = append(written, p)
	}
	return written, nil
}

// inside reports whether path, once links are resolved, is under root.
func inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (n *Node) exportOne(root string, o proto.BlobRef) (string, error) {
	dst := filepath.Join(root, filepath.FromSlash(o.Name))
	if !inside(root, dst) {
		return "", fmt.Errorf("%w %q: outside the destination", blob.ErrBadName, o.Name)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(filepath.Dir(dst)); err != nil || !inside(root, real) {
		return "", fmt.Errorf("%w %q: a link leads out of the destination", blob.ErrBadName, o.Name)
	}
	src, err := n.blobs.Open(o.SHA256)
	if err != nil {
		return "", err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, src)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return "", err
	}
	return dst, nil
}

// WorkDir is the directory a worker uses for a job: <node dir>/work/
// <owner fingerprint>-<task ID>/. A task ID that is not a safe name (a
// hostile owner could send one) maps to a placeholder name instead (FetchInputs and PushOutputs refuse it).
func (n *Node) WorkDir(owner identity.PublicKey, taskID string) string {
	id := taskID
	if queue.ValidTaskID(id) != nil {
		id = "invalid-" + owner.Short()
	}
	return filepath.Join(n.dir, "work", owner.Short()+"-"+id)
}
