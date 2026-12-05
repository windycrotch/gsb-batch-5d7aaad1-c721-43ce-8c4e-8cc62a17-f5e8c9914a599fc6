package node

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"imece/internal/identity"
	"imece/internal/p2p"
	"imece/internal/proto"
	"imece/internal/queue"
)

// maxClaimWait bounds how long a claim may be held open.
const maxClaimWait = 50 * time.Second

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, queue.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, queue.ErrStale), errors.Is(err, queue.ErrState):
		status = http.StatusConflict
	case errors.Is(err, queue.ErrInvalid), errors.Is(err, identity.ErrSignature), errors.Is(err, errBadRequest):
		status = http.StatusBadRequest
	case errors.Is(err, errNotMember):
		status = http.StatusForbidden
	}
	writeJSON(w, status, proto.ErrorResponse{Error: err.Error()})
}

var errBadRequest = errors.New("node: bad request")

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(v); err != nil {
		fail(w, errors.Join(errBadRequest, err))
		return false
	}
	return true
}

type memberHandler func(w http.ResponseWriter, r *http.Request, peer identity.PublicKey)

// members wraps a handler of the peer API. The stream already passed the
// gate (a direct connection to a peer that proved the secret); this checks
// it again, finds the caller's key and applies its rate limit.
func (n *Node) members(h memberHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pid, conn, ok := p2p.Caller(r)
		if !ok || !n.auth.Allowed(conn) {
			writeJSON(w, http.StatusForbidden, proto.ErrorResponse{Error: errNotMember.Error()})
			return
		}
		key, err := p2p.KeyOf(pid)
		if err != nil {
			writeJSON(w, http.StatusForbidden, proto.ErrorResponse{Error: err.Error()})
			return
		}
		if ok, wait := n.peerLim.Load().take(string(key)); !ok {
			tooMany(w, wait)
			return
		}
		// A member that calls us is alive, whether or not we ever dial it. Only
		// last_seen moves: last_error describes our own calls to it.
		_, _ = n.db.Exec(`UPDATE peers SET last_seen=? WHERE node_key=?`, n.now().Unix(), key)
		h(w, r, key)
	}
}

var errNotMember = errors.New("node: not a member of this network")

// handler is the peer API.
func (n *Node) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/peers", n.members(n.handlePeers))
	mux.HandleFunc("POST /v1/claim", n.members(n.handleClaim))
	mux.HandleFunc("POST /v1/heartbeat", n.members(n.handleHeartbeat))
	mux.HandleFunc("POST /v1/block", n.members(n.handleBlock))
	mux.HandleFunc("POST /v1/release", n.members(n.handleRelease))
	mux.HandleFunc("POST /v1/submit", n.members(n.handleSubmit))
	mux.HandleFunc("GET /v1/receipt/{task}", n.members(n.handleReceipt))
	mux.HandleFunc("POST /v1/result", n.members(n.handleResultPush))
	n.blobRoutes(mux)
	return mux
}

func (n *Node) handlePeers(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var in proto.MemberList
	if !readJSON(w, r, &in) {
		return
	}
	n.absorb(peer, in)
	out, err := n.memberList()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (n *Node) handleClaim(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var req proto.ClaimRequest
	if !readJSON(w, r, &req) {
		return
	}
	wait := min(time.Duration(max(req.WaitSeconds, 0))*time.Second, maxClaimWait)
	grant, err := n.Queue.ClaimWait(r.Context(), peer, req.Tags, req.Skip, wait)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.ClaimResponse{Grant: grant})
}

func (n *Node) handleHeartbeat(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var req proto.TaskRef
	if !readJSON(w, r, &req) {
		return
	}
	lease, err := n.Queue.Heartbeat(peer, req.TaskID, req.Attempt, req.Note)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.LeaseResponse{LeaseUntil: lease})
}

func (n *Node) handleBlock(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var req proto.TaskRef
	if !readJSON(w, r, &req) {
		return
	}
	if err := n.Queue.Block(peer, req.TaskID, req.Attempt, req.Question); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (n *Node) handleRelease(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var req proto.TaskRef
	if !readJSON(w, r, &req) {
		return
	}
	if err := n.Queue.Release(peer, req.TaskID, req.Attempt, req.Reason); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (n *Node) handleSubmit(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	var req proto.SubmitRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Envelope.Key != peer {
		fail(w, errors.Join(errBadRequest, errors.New("a node delivers its own submissions only")))
		return
	}
	status, err := n.Queue.Submit(req.Envelope)
	if err != nil {
		fail(w, err)
		return
	}
	resp := proto.ResultResponse{Status: status}
	if status == proto.ResultAccepted {
		if full, err := n.Queue.Result(peer, mustTaskID(req.Envelope)); err == nil {
			resp = full
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// mustTaskID reads the task of a submission Submit has already verified.
func mustTaskID(env identity.Envelope) string {
	var s proto.Submission
	_ = env.Open(proto.TypeSubmission, &s)
	return s.TaskID
}

func (n *Node) handleReceipt(w http.ResponseWriter, r *http.Request, peer identity.PublicKey) {
	res, err := n.Queue.Result(peer, r.PathValue("task"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
