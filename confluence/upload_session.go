package confluence

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/log"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// uploadMultipartMemory is the multipart parse memory threshold, matching the
// historical upload handler. Parts larger than this are spooled to disk by
// net/multipart and can be reopened while the session runs.
const uploadMultipartMemory = 10 << 20

// uploadNotReadyStatus is the explicit status read routes return while an
// upload session for the info-hash is still active. It is deliberately not a
// success response: callers must never observe a partial batch as data.
const uploadNotReadyStatus = http.StatusServiceUnavailable

// UploadSessionState is the lifecycle state of an upload session.
type UploadSessionState int

const (
	// UploadSessionActive means the upload is running and its artifacts are
	// private (staging only, or the canonical batch is not published yet).
	// Read routes report "not ready" for this info-hash.
	UploadSessionActive UploadSessionState = iota
	// UploadSessionCommitted means every piece and the metainfo have been
	// durably published and the upload is readable through the normal routes.
	UploadSessionCommitted
	// UploadSessionFailed means the upload failed or was canceled; its
	// staging artifacts were discarded and the session is removed from the
	// manager so a later upload for the same info-hash starts fresh.
	UploadSessionFailed
)

// UploadSession is the single coordination record for an upload identified by
// its info-hash. The leader request runs the upload pipeline; concurrent
// requests for the same info-hash join the session and wait on Done.
type UploadSession struct {
	ih   metainfo.Hash
	done chan struct{}

	mu    sync.Mutex
	state UploadSessionState
	err   error
	mi    metainfo.MetaInfo
}

func newUploadSession(ih metainfo.Hash) *UploadSession {
	return &UploadSession{ih: ih, done: make(chan struct{})}
}

// InfoHash is the info-hash the session is keyed by.
func (s *UploadSession) InfoHash() metainfo.Hash { return s.ih }

// Done is closed once the session reaches a terminal state.
func (s *UploadSession) Done() <-chan struct{} { return s.done }

// State returns the current state and the terminal error (if any).
func (s *UploadSession) State() (UploadSessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.err
}

// Committed reports whether the upload completed and was published.
func (s *UploadSession) Committed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == UploadSessionCommitted
}

// MetaInfo returns the committed metainfo. It is only meaningful after Commit.
func (s *UploadSession) MetaInfo() metainfo.MetaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mi
}

func (s *UploadSession) commit(mi metainfo.MetaInfo) {
	s.finish(UploadSessionCommitted, mi, nil)
}

func (s *UploadSession) fail(err error) {
	s.finish(UploadSessionFailed, metainfo.MetaInfo{}, err)
}

func (s *UploadSession) finish(state UploadSessionState, mi metainfo.MetaInfo, err error) {
	s.mu.Lock()
	if s.state != UploadSessionActive {
		s.mu.Unlock()
		return
	}
	s.state = state
	s.mi = mi
	s.err = err
	s.mu.Unlock()
	close(s.done)
}

// UploadManager coordinates upload sessions keyed by info-hash.
//
// At most one leader session exists per info-hash at a time. Concurrent
// upload requests for the same hash coalesce onto the leader and receive its
// outcome. Failed sessions are removed so a later upload for the same
// info-hash starts a fresh session; committed sessions are retained so
// duplicate uploads replay the published result and the read gate can tell
// "ready" (committed) apart from "in progress" (active).
type UploadManager struct {
	mu       sync.Mutex
	sessions map[metainfo.Hash]*UploadSession
}

// NewUploadManager creates an empty upload session manager.
func NewUploadManager() *UploadManager {
	return &UploadManager{sessions: make(map[metainfo.Hash]*UploadSession)}
}

// Acquire registers a leader session for ih. If a session already exists for
// ih, the caller joins it as a waiter and leader is false.
func (m *UploadManager) Acquire(ih metainfo.Hash) (s *UploadSession, leader bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions == nil {
		m.sessions = make(map[metainfo.Hash]*UploadSession)
	}
	if s, ok := m.sessions[ih]; ok {
		return s, false
	}
	s = newUploadSession(ih)
	m.sessions[ih] = s
	return s, true
}

// Get returns the current session for ih, or nil if none is registered.
func (m *UploadManager) Get(ih metainfo.Hash) *UploadSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[ih]
}

// Remove drops s from the table when it is still the registered session for
// ih. It is used after a failed/canceled leader so retries can start anew.
func (m *UploadManager) Remove(ih metainfo.Hash, s *UploadSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.sessions[ih]; ok && cur == s {
		delete(m.sessions, ih)
	}
}

// UploadHookSet contains optional callbacks for observing and controlling
// upload sessions. The zero value is ready to use; nil callbacks are ignored.
// These hooks are primarily intended for deterministic tests.
type UploadHookSet struct {
	// SessionStarted is invoked on the leader goroutine immediately after the
	// session is registered and before any artifacts are written.
	SessionStarted func(ih metainfo.Hash)
	// WaiterJoined is invoked when an upload request joins an existing
	// session instead of leading it.
	WaiterJoined func(ih metainfo.Hash)
	// StageDirectory is invoked with the private staging directory created
	// for the session. The directory is removed when the session ends.
	StageDirectory func(ih metainfo.Hash, dir string)
	// BeforePieceWrite is invoked before each piece is written to the private
	// staging store. Returning a non-nil error aborts the session and triggers
	// cleanup. The passed context is the upload request context, so tests can
	// block until cancellation is observed.
	BeforePieceWrite func(ctx context.Context, pieceIndex int) error
	// BeforePublishPiece is invoked before each piece is copied from the
	// completed staging batch into the canonical piece storage. Returning a
	// non-nil error aborts the publish and triggers canonical cleanup.
	BeforePublishPiece func(ctx context.Context, pieceIndex int) error
}

func (h *Handler) uploadManager() *UploadManager {
	// Every call goes through the Once so lazy initialization of h.Uploads is
	// synchronized with all returning reads, even under concurrent first
	// requests. A manager supplied by the embedder is preserved.
	h.uploadsOnce.Do(func() {
		if h.Uploads == nil {
			h.Uploads = NewUploadManager()
		}
	})
	return h.Uploads
}

// uploadHooks returns a consistent copy of the hook set. Tests and embedders
// install hooks before serving traffic; the RWMutex makes hook installation
// and invocation race-clean.
func (h *Handler) uploadHooks() UploadHookSet {
	h.hooksMu.RLock()
	defer h.hooksMu.RUnlock()
	return h.UploadHooks
}

// uploadReadBlocked reports whether read routes must answer "not ready" for
// ih: a session exists and has not committed its complete batch yet.
func (h *Handler) uploadReadBlocked(ih metainfo.Hash) bool {
	sess := h.uploadManager().Get(ih)
	return sess != nil && !sess.Committed()
}

// uploadFile is one parsed multipart file participating in an upload.
type uploadFile struct {
	Header *multipart.FileHeader
	// Path is the cleaned, '/' -separated path components declared in the
	// multipart filename (the top directory may have been stripped).
	Path []string
}

// uploadHandler implements POST /upload.
//
// The upload runs as an explicit lifecycle session:
//
//  1. Parse and validate the multipart request.
//  2. Hash the content to derive the info and info-hash (no shared storage).
//  3. Acquire the per-info-hash session: one leader writes; concurrent
//     requests coalesce onto it.
//  4. The leader stages every piece in a private directory, then publishes
//     the complete batch into the canonical piece storage and only then
//     persists the metainfo. The session becomes committed only after both
//     commits succeed, opening the read gate.
//  5. On failure or cancellation the staging area is discarded and any
//     published artifacts are removed; the session is deregistered, so no
//     partial batch can ever be read and a retry starts clean.
func (h *Handler) uploadHandler(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(uploadMultipartMemory); err != nil {
		http.Error(w, fmt.Sprintf("parsing multipart form: %s", err), http.StatusInternalServerError)
		return
	}
	if r.MultipartForm != nil {
		// Release any spooled multipart temp files when the request ends.
		defer r.MultipartForm.RemoveAll()
	}
	name, files, err := parseUploadForm(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	info := &metainfo.Info{Name: name}
	for _, f := range files {
		info.Files = append(info.Files, metainfo.FileInfo{
			Length:   f.Header.Size,
			Path:     f.Path,
			PathUtf8: f.Path,
		})
	}
	info.PieceLength = metainfo.ChoosePieceLength(info.TotalLength())

	// Phase 1: compute piece hashes. This is CPU/IO over the parsed multipart
	// files and touches no shared storage, so it is safe for every concurrent
	// request to run it before session arbitration.
	mi, err := hashUploadInfo(r.Context(), info, files)
	if err != nil {
		if r.Context().Err() != nil {
			// The client disconnected during hashing; nothing was published.
			return
		}
		log.Printf("error hashing upload %q: %v", name, err)
		http.Error(w, fmt.Sprintf("computing piece hashes: %s", err), http.StatusInternalServerError)
		return
	}
	ih := mi.HashInfoBytes()

	sess, leader := h.uploadManager().Acquire(ih)
	if !leader {
		h.joinUploadSession(w, r, sess)
		return
	}
	h.runUploadLeader(w, r, sess, mi, info, files)
}

// parseUploadForm extracts the upload name and file path metadata from a
// parsed multipart form, preserving the historical path handling (the
// filename from Content-Disposition is used because FileHeader.Filename may
// strip directory components).
func parseUploadForm(r *http.Request) (string, []*uploadFile, error) {
	values := r.MultipartForm.Value
	nameValues := values["name"]
	if len(nameValues) == 0 || nameValues[0] == "" {
		return "", nil, errors.New(`missing non-empty form field "name"`)
	}
	name := nameValues[0]
	stripTopDirectory := len(values["strip-top-directory"]) > 0

	headers := r.MultipartForm.File["files"]
	if len(headers) == 0 {
		return "", nil, errors.New(`missing multipart file field "files"`)
	}
	files := make([]*uploadFile, 0, len(headers))
	for _, fh := range headers {
		_, params, err := mime.ParseMediaType(fh.Header.Get("Content-Disposition"))
		if err != nil {
			return "", nil, fmt.Errorf("parsing file content-disposition: %w", err)
		}
		filename, ok := params["filename"]
		if !ok {
			return "", nil, errors.New("missing filename in Content-Disposition")
		}
		// Can't use multipart.FileHeader.Filename because it's stripped of
		// directory components.
		pathParts := strings.Split(filename, "/")
		if len(pathParts) > 1 && stripTopDirectory {
			// Raw HTML directory uploads select the parent directory; this
			// option strips that top-level directory name.
			pathParts = pathParts[1:]
		}
		for _, part := range pathParts {
			if part == "" || part == "." || part == ".." {
				return "", nil, fmt.Errorf("unsafe path component %q in filename %q", part, filename)
			}
		}
		files = append(files, &uploadFile{Header: fh, Path: pathParts})
	}
	return name, files, nil
}

// hashUploadInfo streams the concatenated upload files through the BEP 3
// piece hasher and returns the ready-to-save MetaInfo. The returned error
// wraps the context cancellation when the request is aborted.
func hashUploadInfo(ctx context.Context, info *metainfo.Info, files []*uploadFile) (metainfo.MetaInfo, error) {
	piecesReader, piecesWriter := io.Pipe()
	generateErrCh := make(chan error, 1)
	go func() {
		pieces, err := metainfo.GeneratePieces(piecesReader, info.PieceLength, nil)
		if err == nil {
			// Happens-before the channel receive below via the send.
			info.Pieces = pieces
		}
		generateErrCh <- err
	}()

	feedErr := writeUploadFiles(ctx, piecesWriter, files)
	if feedErr != nil {
		_ = piecesWriter.CloseWithError(feedErr)
	} else {
		_ = piecesWriter.Close()
	}
	if genErr := <-generateErrCh; genErr != nil {
		return metainfo.MetaInfo{}, genErr
	}
	if feedErr != nil {
		return metainfo.MetaInfo{}, feedErr
	}
	return metainfo.MetaInfo{
		InfoBytes:    bencode.MustMarshal(info),
		CreatedBy:    "anacrolix/confluence upload",
		CreationDate: time.Now().Unix(),
	}, nil
}

// contextReader aborts reads promptly when ctx is canceled.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	if err == nil {
		if cerr := c.ctx.Err(); cerr != nil {
			return n, cerr
		}
	}
	return n, err
}

// writeUploadFiles copies the multipart files in order into w, honoring ctx.
// Each opened part is closed.
func writeUploadFiles(ctx context.Context, w io.Writer, files []*uploadFile) error {
	for _, f := range files {
		file, err := f.Header.Open()
		if err != nil {
			return fmt.Errorf("opening file %q: %w", f.Header.Filename, err)
		}
		err = copyContextAware(ctx, w, file)
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("copying uploaded file %q: %w", f.Header.Filename, err)
		}
	}
	return nil
}

func copyContextAware(ctx context.Context, w io.Writer, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := io.Copy(w, &contextReader{ctx: ctx, r: r})
	return err
}

// joinUploadSession handles a request that lost session arbitration to an
// existing leader. It waits for the leader's outcome and replays the
// committed metainfo, or reports the leader's failure as a conflict. A
// canceled waiter only abandons its own wait; the leader is unaffected.
func (h *Handler) joinUploadSession(w http.ResponseWriter, r *http.Request, sess *UploadSession) {
	if hook := h.uploadHooks().WaiterJoined; hook != nil {
		hook(sess.InfoHash())
	}
	select {
	case <-sess.Done():
	case <-r.Context().Done():
		return
	}
	state, sessErr := sess.State()
	switch state {
	case UploadSessionCommitted:
		h.writeUploadResponse(w, r, sess.MetaInfo())
	case UploadSessionFailed:
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, fmt.Sprintf("concurrent upload for infohash %s failed: %s; retry the upload",
			sess.InfoHash().HexString(), sessErr), http.StatusConflict)
	default:
		http.Error(w, "upload session finished without a result", http.StatusServiceUnavailable)
	}
}

// runUploadLeader drives the session for the request that won arbitration and
// translates the outcome into the HTTP response.
func (h *Handler) runUploadLeader(
	w http.ResponseWriter,
	r *http.Request,
	sess *UploadSession,
	mi metainfo.MetaInfo,
	info *metainfo.Info,
	files []*uploadFile,
) {
	ctx := r.Context()
	ih := sess.InfoHash()
	if hook := h.uploadHooks().SessionStarted; hook != nil {
		hook(ih)
	}

	var committedMI metainfo.MetaInfo
	var err error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("upload panicked: %v\n%s", rec, debug.Stack())
			}
		}()
		committedMI, err = h.executeUpload(ctx, mi, info, files)
	}()

	if err != nil {
		// Terminal state first so waiters and the read gate observe failure;
		// then deregister so a retry can lead a fresh session.
		sess.fail(err)
		h.uploadManager().Remove(ih, sess)
		if ctx.Err() != nil {
			// The client disconnected; there is no response left to write and
			// executeUpload already discarded staging/published artifacts.
			log.Printf("upload session %s canceled: %v", ih.HexString(), err)
			return
		}
		log.Printf("upload session %s failed: %v", ih.HexString(), err)
		http.Error(w, fmt.Sprintf("upload failed: %s", err), http.StatusInternalServerError)
		return
	}

	// Publish the info into the in-process torrent client as well. This also
	// revives any info-less Torrent handle an early read (during the hashing
	// phase, before session arbitration) may have created for the same hash,
	// so subsequent reads do not block forever.
	h.publishUploadToClient(committedMI)

	// The batch and metainfo are durable and the client has the info: open
	// the gate and release waiters.
	sess.commit(committedMI)
	h.writeUploadResponse(w, r, committedMI)
}

// executeUpload runs the staged commit protocol. On any error or context
// cancellation the private staging directory is removed and any canonical
// artifacts from a partial publish are cleaned. The canonical piece storage
// and the metainfo are only touched after the complete batch is staged.
func (h *Handler) executeUpload(
	ctx context.Context,
	mi metainfo.MetaInfo,
	info *metainfo.Info,
	files []*uploadFile,
) (metainfo.MetaInfo, error) {
	ih := mi.HashInfoBytes()
	if h.Storage == nil {
		return mi, errors.New("handler has no piece storage configured")
	}
	if err := ctx.Err(); err != nil {
		return mi, err
	}
	hooks := h.uploadHooks()

	// 1. Private staging area backed by a file storage partitioned by
	// info-hash. No read route can reach this directory.
	stageDir, err := os.MkdirTemp("", "confluence-upload-"+ih.HexString()[:8]+"-")
	if err != nil {
		return mi, fmt.Errorf("creating staging directory: %w", err)
	}
	stageImpl := storage.NewFileByInfoHash(stageDir)
	stageTorrent, err := storage.NewClient(stageImpl).OpenTorrent(ctx, info, ih)
	if err != nil {
		_ = stageImpl.Close()
		_ = os.RemoveAll(stageDir)
		return mi, fmt.Errorf("opening staging storage: %w", err)
	}
	stageClosed := false
	closeStage := func() {
		if stageClosed {
			return
		}
		stageClosed = true
		if stageTorrent.Close != nil {
			_ = stageTorrent.Close()
		}
		_ = stageImpl.Close()
	}
	discardStage := func() {
		closeStage()
		if rmErr := os.RemoveAll(stageDir); rmErr != nil {
			log.Printf("warning: failed to remove staging directory %s: %v", stageDir, rmErr)
		}
	}
	stageDiscarded := false
	defer func() {
		if !stageDiscarded {
			// Covers error returns and panics during the staged phase.
			discardStage()
		}
	}()
	if hooks.StageDirectory != nil {
		hooks.StageDirectory(ih, stageDir)
	}

	// 2. Write and mark complete every piece of the single staged batch.
	if err := h.writePiecesToStore(ctx, hooks, info, stageTorrent, files); err != nil {
		return mi, fmt.Errorf("storing upload pieces in staging: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return mi, err
	}

	// 3. Publish the complete staged batch into the canonical piece storage
	// that the torrent client's read path uses.
	canonTorrent, err := h.Storage.OpenTorrent(ctx, info, ih)
	if err != nil {
		h.removePublishedArtifacts(ctx, ih)
		return mi, fmt.Errorf("opening canonical piece storage: %w", err)
	}
	if err := copyStagedPieces(ctx, hooks, info, stageTorrent, canonTorrent); err != nil {
		if canonTorrent.Close != nil {
			_ = canonTorrent.Close()
		}
		h.removePublishedArtifacts(ctx, ih)
		return mi, fmt.Errorf("publishing staged pieces: %w", err)
	}
	if err := canonTorrent.Close(); err != nil {
		h.removePublishedArtifacts(ctx, ih)
		return mi, fmt.Errorf("closing canonical piece storage: %w", err)
	}

	// The canonical store now holds the complete, consistent batch; the
	// staging area can be discarded.
	stageDiscarded = true
	discardStage()

	// 4. Persist the metainfo. This is the durable visibility commit point:
	// all pieces are already complete in canonical storage, and the session
	// gate stays closed until runUploadLeader commits the session.
	if err := h.saveMetaInfo(mi, ih); err != nil {
		h.removePublishedArtifacts(ctx, ih)
		return mi, fmt.Errorf("saving metainfo: %w", err)
	}
	return mi, nil
}

// removePublishedArtifacts best-effort removes canonical pieces and metainfo
// written by a session whose commit phase failed. It is only called after the
// session touched the canonical stores; staging-phase failures never reach
// here because their writes stay in the private staging directory (the defer
// removes it).
func (h *Handler) removePublishedArtifacts(ctx context.Context, ih metainfo.Hash) {
	if h.RemoveUploadArtifacts != nil {
		if err := h.RemoveUploadArtifacts(ctx, ih); err != nil {
			log.Printf("warning: removing canonical upload pieces for %s: %v", ih.HexString(), err)
		}
	}
	if err := h.deleteMetaInfo(ih); err != nil {
		log.Printf("warning: removing uploaded metainfo for %s: %v", ih.HexString(), err)
	}
}

// writePiecesToStore streams the concatenated upload files into t one piece
// at a time, writing the full piece before marking it complete. It is
// context-aware and invokes the optional BeforePieceWrite hook.
func (h *Handler) writePiecesToStore(
	ctx context.Context,
	hooks UploadHookSet,
	info *metainfo.Info,
	t *storage.Torrent,
	files []*uploadFile,
) error {
	r, w := io.Pipe()
	go func() {
		// The pipe writer is closed by the loop on abort paths too; closing
		// twice is harmless.
		if err := writeUploadFiles(ctx, w, files); err != nil {
			_ = w.CloseWithError(err)
		} else {
			_ = w.Close()
		}
	}()
	defer r.Close()

	buf := make([]byte, info.PieceLength)
	for pieceIndex := 0; ; pieceIndex++ {
		if err := ctx.Err(); err != nil {
			_ = w.CloseWithError(err)
			return err
		}
		if hooks.BeforePieceWrite != nil {
			if err := hooks.BeforePieceWrite(ctx, pieceIndex); err != nil {
				_ = w.CloseWithError(err)
				return err
			}
		}
		numRead, err := io.ReadFull(r, buf)
		switch err {
		case nil, io.ErrUnexpectedEOF:
			// A short read is expected for the final piece.
		case io.EOF:
			// No bytes for this piece: the stream ended after the previous one.
			return nil
		default:
			return fmt.Errorf("reading piece %d: %w", pieceIndex, err)
		}
		piece := t.Piece(info.Piece(pieceIndex))
		numWritten, err := piece.WriteAt(buf[:numRead], 0)
		if err != nil {
			return fmt.Errorf("writing piece %d: %w", pieceIndex, err)
		}
		if numWritten != numRead {
			return fmt.Errorf("writing piece %d: short write (%d of %d bytes)", pieceIndex, numWritten, numRead)
		}
		if err := piece.MarkComplete(); err != nil {
			return fmt.Errorf("marking piece %d complete: %w", pieceIndex, err)
		}
	}
}

// copyStagedPieces copies every piece of the staged batch into the canonical
// torrent storage, marking each canonical piece complete. The whole copy is
// driven by the single staged batch, so canonical data cannot mix batches.
func copyStagedPieces(
	ctx context.Context,
	hooks UploadHookSet,
	info *metainfo.Info,
	src, dst *storage.Torrent,
) error {
	buf := make([]byte, info.PieceLength)
	for i := 0; i < info.NumPieces(); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if hooks.BeforePublishPiece != nil {
			if err := hooks.BeforePublishPiece(ctx, i); err != nil {
				return err
			}
		}
		p := info.Piece(i)
		n := p.Length()
		pieceBuf := buf[:n]
		srcPiece := src.Piece(p)
		if _, err := io.ReadFull(io.NewSectionReader(srcPiece, 0, n), pieceBuf); err != nil {
			return fmt.Errorf("reading staged piece %d: %w", i, err)
		}
		dstPiece := dst.Piece(p)
		numWritten, err := dstPiece.WriteAt(pieceBuf, 0)
		if err != nil {
			return fmt.Errorf("publishing piece %d: %w", i, err)
		}
		if int64(numWritten) != n {
			return fmt.Errorf("publishing piece %d: short write (%d of %d)", i, numWritten, n)
		}
		if err := dstPiece.MarkComplete(); err != nil {
			return fmt.Errorf("marking published piece %d complete: %w", i, err)
		}
	}
	return nil
}

// publishUploadToClient makes the committed info immediately available to the
// in-process torrent client. Read requests normally add the torrent and load
// the cached metainfo themselves, but a read that raced ahead during the
// hashing phase may have created an info-less Torrent handle that
// AddTorrentInfoHash reuses.
func (h *Handler) publishUploadToClient(mi metainfo.MetaInfo) {
	if h.TC == nil {
		return
	}
	ih := mi.HashInfoBytes()
	t, _ := h.TC.AddTorrentInfoHash(ih)
	if err := t.SetInfoBytes(mi.InfoBytes); err != nil {
		log.Printf("publishing upload info for %s to client: %v", ih.HexString(), err)
		return
	}
	if h.OnNewTorrent != nil {
		// Run the same embedder initialization a read-created torrent gets
		// (trackers, spec merges, ...).
		h.OnNewTorrent(t, &mi)
		return
	}
	if spec, err := torrent.TorrentSpecFromMetaInfoErr(&mi); err == nil {
		if err := t.MergeSpec(spec); err != nil {
			log.Printf("merging upload spec for %s: %v", ih.HexString(), err)
		}
	}
}

// writeUploadResponse writes the bencoded metainfo as the upload response. The
// runtime-only ModifyUploadMetainfo hook is applied to a copy so the published
// session metainfo stays exactly the bytes that were persisted.
func (h *Handler) writeUploadResponse(w http.ResponseWriter, r *http.Request, mi metainfo.MetaInfo) {
	respMI := mi
	if h.ModifyUploadMetainfo != nil {
		h.ModifyUploadMetainfo(&respMI)
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	if err := respMI.Write(w); err != nil {
		log.Printf("writing upload response for %s: %v", mi.HashInfoBytes().HexString(), err)
	}
}

// deleteMetaInfo removes the persisted metainfo for ih from whichever
// metainfo backend the handler is configured with. Backends that only
// implement Put/Get and do not support deletion are left untouched; on the
// failure paths that call this the session may not have published a metainfo
// at all, and any partial write is best-effort removed where supported.
func (h *Handler) deleteMetaInfo(ih metainfo.Hash) error {
	if h.MetainfoStorageInterface != nil {
		if deleter, ok := h.MetainfoStorageInterface.(interface{ Delete(metainfo.Hash) error }); ok {
			return deleter.Delete(ih)
		}
		if rp, ok := h.MetainfoStorageInterface.(ResourceProviderMetainfoStorage); ok {
			i, err := rp.Provider.NewInstance(rp.pathForInfohash(ih))
			if err != nil {
				return err
			}
			return i.Delete()
		}
		return nil
	}
	key := path.Join(h.metainfoCacheDir(), ih.HexString()+".torrent")
	if h.MetainfoStorage != nil {
		return h.MetainfoStorage.NewBlobRef(key).Delete()
	}
	if err := os.Remove(filepath.FromSlash(key)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
