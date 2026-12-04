package node

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"imece/internal/blob"
	"imece/internal/identity"
	"imece/internal/proto"
	"imece/internal/queue"
)

// DefaultMaxBlobBytes is the size cap of one file when Options leaves it unset.
const DefaultMaxBlobBytes = 256 << 20

func (o Options) maxBlob() int64 {
	if o.MaxBlobBytes > 0 {
		return o.MaxBlobBytes
	}
	return DefaultMaxBlobBytes
}

// blobRoutes registers the blob endpoints of the peer API.
func (n *Node) blobRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/blob/{sha}", n.members(n.handleBlobGet))
	mux.HandleFunc("PUT /v1/blob/{sha}", n.members(n.handleBlobPut))
}

func hasInput(t queue.Task, sha string) bool {
	return slices.ContainsFunc(t.Inputs, func(r proto.BlobRef) bool { return r.SHA256 == sha })
}

// mayRead reports whether peer holds a task of this node that lists the blob
// as an input.
func (n *Node) mayRead(peer identity.PublicKey, sha string) bool {
	held, err := n.Queue.HeldBy(peer)
	return err == nil && slices.ContainsFunc(held, func(t queue.Task) bool { return hasInput(t, sha) })
}

// mayWrite reports whether peer holds a running task of this node.
func (n *Node) mayWrite(peer identity.PublicKey) bool {
	held, err := n.Queue.HeldBy(peer)
	return err == nil && slices.ContainsFunc(held, func(t queue.Task) bool { return t.Status == queue.Running })
}

// handleBlobGet serves an input file to the member that holds its task. Every
// other caller gets the same 404, whether or not the blob exists.
func (n *Node) handleBlobGet(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	sha := r.PathValue("sha")
	if !blob.ValidSHA(sha) || !n.mayRead(peer, sha) {
		writeJSON(w, http.StatusNotFound, proto.ErrorResponse{Error: "no such blob"})
		return
	}
	f, err := n.blobs.Open(sha)
	if err != nil {
		writeJSON(w, http.StatusNotFound, proto.ErrorResponse{Error: "no such blob"})
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// handleBlobPut stores a result file sent by a member that holds a running
// task. The body must hash to the address in the path.
func (n *Node) handleBlobPut(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	if !n.mayWrite(peer) {
		writeJSON(w, http.StatusForbidden, proto.ErrorResponse{Error: "node: no running task held"})
		return
	}
	sha := r.PathValue("sha")
	if !blob.ValidSHA(sha) {
		fail(w, errors.Join(errBadRequest, blob.ErrBadHash))
		return
	}
	if r.ContentLength > n.maxBlob.Load() {
		writeJSON(w, http.StatusRequestEntityTooLarge, proto.ErrorResponse{Error: blob.ErrTooLarge.Error()})
		return
	}
	body := http.MaxBytesReader(w, r.Body, n.maxBlob.Load())
	_, _, err := n.blobs.Put(body, sha, n.maxBlob.Load())
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, blob.ErrTooLarge) || errors.As(err, &tooBig):
		writeJSON(w, http.StatusRequestEntityTooLarge, proto.ErrorResponse{Error: blob.ErrTooLarge.Error()})
	case errors.Is(err, blob.ErrMismatch):
		fail(w, errors.Join(errBadRequest, err))
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}
