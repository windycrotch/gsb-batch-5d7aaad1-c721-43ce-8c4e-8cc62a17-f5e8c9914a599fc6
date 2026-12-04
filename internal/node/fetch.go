package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
	"imece/internal/queue"
)

// do sends a streaming request to a member. build makes the request for the
// given base URL. A non-2xx answer is a *RemoteError and the body is closed;
// otherwise the caller closes the body.
func (n *Node) do(member identity.PublicKey, build func(base string) (*http.Request, error)) (*http.Response, error) {
	c, err := n.client(member)
	if err != nil {
		return nil, err
	}
	req, err := build(p2p.BaseURL)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		if req.Context().Err() == nil {
			n.sawPeer(member, err.Error())
		}
		return nil, err
	}
	n.sawPeer(member, "")
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, remoteError(resp)
	}
	return resp, nil
}

func remoteError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	var e proto.ErrorResponse
	_ = json.Unmarshal(raw, &e)
	return &RemoteError{Status: resp.StatusCode, Msg: e.Error}
}

// FetchInputs downloads every input of a running job from its owner into
// WorkDir(owner, taskID)/inputs/ and returns that directory. Each file is
// checked against its size and hash; a file already there that matches is
// kept, so a repeated call resumes at file granularity.
func (n *Node) FetchInputs(ctx context.Context, owner identity.PublicKey, taskID string) (string, error) {
	j, err := n.runningJob(owner, taskID)
	if err != nil {
		return "", err
	}
	if err := queue.ValidTaskID(taskID); err != nil {
		return "", err
	}
	inputs := j.Grant.Task.Inputs
	if err := blob.ValidNames(inputs); err != nil {
		return "", err
	}
	dir := filepath.Join(n.WorkDir(owner, taskID), "inputs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for _, in := range inputs {
		if err := n.fetchOne(ctx, owner, dir, in); err != nil {
			var remote *RemoteError
			if errors.As(err, &remote) && remote.Status == http.StatusNotFound {
				// The owner gives an input only to the worker that holds its
				// task, so a 404 can mean that this attempt no longer counts:
				// for example, its lease ran out while this node was down. A
				// heartbeat asks the owner, and marks the job lost if so.
				if _, herr := n.Heartbeat(ctx, owner, taskID, ""); errors.Is(herr, ErrLost) {
					return "", herr
				}
			}
			return "", fmt.Errorf("node: input %q: %w", in.Name, err)
		}
	}
	return dir, nil
}

// fileMatches reports whether path holds exactly the referenced content.
func fileMatches(path string, ref proto.BlobRef) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return err == nil && n == ref.Size && hex.EncodeToString(h.Sum(nil)) == ref.SHA256
}

func (n *Node) fetchOne(ctx context.Context, owner identity.PublicKey, dir string, in proto.BlobRef) error {
	if in.Size < 0 || in.Size > n.maxBlob.Load() || !blob.ValidSHA(in.SHA256) {
		return fmt.Errorf("%w: size %d, limit %d", blob.ErrTooLarge, in.Size, n.maxBlob.Load())
	}
	dst := filepath.Join(dir, filepath.FromSlash(in.Name))
	if fileMatches(dst, in) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	resp, err := n.do(owner, func(base string) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/blob/"+in.SHA256, nil)
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".part-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	got, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, in.Size+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return err
	case got != in.Size:
		return fmt.Errorf("%w: got %d bytes, expected %d", blob.ErrMismatch, got, in.Size)
	case hex.EncodeToString(h.Sum(nil)) != in.SHA256:
		return blob.ErrMismatch
	}
	return os.Rename(tmp.Name(), dst)
}

// PushOutputs uploads files to the owner of a running job and returns the
// references to put in Result.Outputs. paths maps the name the owner will see
// (see blob.ValidName) to a local file.
func (n *Node) PushOutputs(ctx context.Context, owner identity.PublicKey, taskID string, paths map[string]string) ([]proto.BlobRef, error) {
	if _, err := n.runningJob(owner, taskID); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(paths))
	for name := range paths {
		names = append(names, name)
	}
	slices.Sort(names)
	refs := make([]proto.BlobRef, 0, len(names))
	for _, name := range names {
		ref, err := hashFile(paths[name])
		if err != nil {
			return nil, err
		}
		if ref.Size > n.maxBlob.Load() {
			return nil, fmt.Errorf("%w: %s is %d bytes, the limit is %d", blob.ErrTooLarge, paths[name], ref.Size, n.maxBlob.Load())
		}
		ref.Name = name
		refs = append(refs, ref)
	}
	if err := blob.ValidNames(refs); err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if err := n.putOne(ctx, owner, paths[ref.Name], ref); err != nil {
			return nil, fmt.Errorf("node: output %q: %w", ref.Name, err)
		}
	}
	return refs, nil
}

func hashFile(path string) (proto.BlobRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return proto.BlobRef{}, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || fi.IsDir() {
		return proto.BlobRef{}, errors.Join(err, fmt.Errorf("node: %s is not a file", path))
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	return proto.BlobRef{SHA256: hex.EncodeToString(h.Sum(nil)), Size: size}, err
}

func (n *Node) putOne(ctx context.Context, owner identity.PublicKey, path string, ref proto.BlobRef) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	resp, err := n.do(owner, func(base string) (*http.Request, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/v1/blob/"+ref.SHA256, io.LimitReader(f, ref.Size))
		if err != nil {
			return nil, err
		}
		req.ContentLength = ref.Size
		req.Header.Set("Content-Type", "application/octet-stream")
		return req, nil
	})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
