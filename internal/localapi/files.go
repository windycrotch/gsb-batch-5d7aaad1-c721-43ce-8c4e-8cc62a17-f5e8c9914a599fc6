package localapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"imece/internal/blob"
	"imece/internal/gitx"
	"imece/internal/proto"
	"imece/internal/queue"
)

// fileRoutes registers the endpoints that move files.
func (s *Server) fileRoutes(mux *http.ServeMux) {
	p := Prefix
	mux.HandleFunc("POST "+p+"/inputs", route(s.addInput))
	mux.HandleFunc("POST "+p+"/inputs/upload", s.upload)
	mux.HandleFunc("POST "+p+"/tasks/{id}/export", route(s.export))
	mux.HandleFunc("POST "+p+"/tasks/{id}/fetch", route(s.fetch))
	mux.HandleFunc("GET "+p+"/tasks/{id}/output", s.output)
	mux.HandleFunc("POST "+p+"/jobs/{owner}/{task}/inputs", route(s.inputs))
}

// absolute refuses a path that is not absolute: the node's working directory
// is not the caller's, so clients send absolute paths.
func absolute(path string) error {
	if !filepath.IsAbs(path) {
		return badRequest{fmt.Errorf("the path %q must be absolute", path)}
	}
	return nil
}

func (s *Server) post(_ context.Context, _ *http.Request, in PostRequest) (queue.Task, error) {
	nt, err := s.compose(in)
	if err != nil {
		return queue.Task{}, err
	}
	return s.node.Queue.Post(nt)
}

func (s *Server) addInput(_ context.Context, _ *http.Request, in FileArg) (proto.BlobRef, error) {
	if err := absolute(in.Path); err != nil {
		return proto.BlobRef{}, err
	}
	return s.node.AddInput(in.Path, in.Name)
}

// upload stores the request's body as an input named by the query's name,
// for a client that has a file's bytes but not its path (the dashboard).
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	ref, err := s.node.AddInputFrom(r.Body, r.URL.Query().Get("name"))
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ref)
}

// compose turns the files and the repository of a request into inputs of the
// task, and checks the names of all inputs.
func (s *Server) compose(in PostRequest) (queue.NewTask, error) {
	nt := in.NewTask
	if in.Report && !strings.Contains(nt.Body, ReportSteps) {
		nt.Body = strings.TrimRight(nt.Body, "\r\n \t")
		if nt.Body != "" {
			nt.Body += "\n\n"
		}
		nt.Body += ReportSteps
	}
	if len(in.Files) == 0 && in.Repo == nil {
		return nt, nil
	}
	for _, f := range in.Files {
		if err := absolute(f.Path); err != nil {
			return nt, err
		}
		ref, err := s.node.AddInput(f.Path, f.Name)
		if err != nil {
			return nt, err
		}
		nt.Inputs = append(nt.Inputs, ref)
	}
	if in.Repo != nil {
		if err := s.addRepo(&nt, *in.Repo); err != nil {
			return nt, err
		}
	}
	if err := blob.ValidNames(nt.Inputs); err != nil {
		return nt, badRequest{err}
	}
	return nt, nil
}

// addRemote names the repository the worker clones and the base commit in
// the task's text. The base is pinned to a hash here, so the worker starts
// from the commit the owner meant.
func addRemote(nt *queue.NewTask, repo RepoArg) error {
	if nt.Scope == proto.ScopeFiles || len(repo.Paths) > 0 {
		return badRequest{errors.New("a remote repository is cloned whole: use scope snapshot or full, without paths")}
	}
	url, base, baseBranch := repo.URL, "", ""
	if repo.Branch != "" {
		if err := gitx.CheckBranch(repo.Branch); err != nil {
			return badRequest{err}
		}
	}
	if repo.Tip {
		// Nothing is resolved here: this node may have no git and no access.
		if repo.Dir != "" || repo.Remote || url == "" {
			return badRequest{errors.New("tip goes with url only: with a repository on this machine, the base commit is pinned from it")}
		}
		if err := gitx.CheckRemote(url); err != nil {
			return badRequest{err}
		}
		if b := repo.Base; b != "" && b != "HEAD" {
			if err := gitx.CheckBranch(b); err != nil {
				return badRequest{fmt.Errorf("with tip, base names a branch of the remote (or is empty for its default branch): %w", err)}
			}
			baseBranch = b
		}
		nt.Body = withRemote(nt.Body, remoteTask{URL: url, Branch: repo.Branch, BaseBranch: baseBranch, Tip: true})
		return nil
	}
	if repo.Remote && repo.Dir == "" {
		return badRequest{errors.New("remote reads the URL of a repository: pass its dir, or pass url")}
	}
	if repo.Dir != "" {
		if err := absolute(repo.Dir); err != nil {
			return err
		}
		if url == "" {
			u, err := gitx.RemoteURL(repo.Dir)
			if err != nil {
				return badRequest{err}
			}
			url = u
		}
		c, err := gitx.Head(repo.Dir, repo.Base)
		if err != nil {
			return badRequest{err}
		}
		if !gitx.OnRemote(repo.Dir, c) {
			return badRequest{fmt.Errorf("commit %s is not on any remote branch, so the worker cannot fetch it: push it first, "+
				"or send the repository itself (scope snapshot, no url)", c[:12])}
		}
		base = c
		baseBranch = gitx.UpstreamBranch(repo.Dir, repo.Base, url)
	}
	if err := gitx.CheckRemote(url); err != nil {
		return badRequest{err}
	}
	if base == "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		c, b, err := gitx.ResolveRemote(ctx, url, repo.Base)
		if err != nil {
			return badRequest{err}
		}
		base, baseBranch = c, b
	}
	nt.Body = withRemote(nt.Body, remoteTask{URL: url, Base: base, Branch: repo.Branch, BaseBranch: baseBranch})
	return nil
}

// addRepo adds the repository as inputs: a bundle named RepoBundle for
// "snapshot" and "full" (and the base line in the task's text), plain files
// for "files".
func (s *Server) addRepo(nt *queue.NewTask, repo RepoArg) error {
	if repo.URL == "" && !repo.Remote {
		if err := absolute(repo.Dir); err != nil {
			return err
		}
	}
	scope := firstNonEmpty(repo.Scope, nt.Scope, proto.ScopeSnapshot)
	if nt.Scope != "" && nt.Scope != scope {
		return badRequest{fmt.Errorf("the task's scope %q differs from the repository's %q", nt.Scope, scope)}
	}
	nt.Scope = scope
	if repo.URL != "" || repo.Remote {
		return addRemote(nt, repo)
	}
	if repo.Branch != "" {
		return badRequest{errors.New("branch names a branch of a remote repository: pass it with url or remote")}
	}
	if scope == proto.ScopeFiles {
		return s.addTreeFiles(nt, repo)
	}
	tmp, err := os.MkdirTemp("", "imece-post-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	out := filepath.Join(tmp, RepoBundle)
	base := firstNonEmpty(repo.Base, "HEAD")
	var commit string
	switch scope {
	case proto.ScopeSnapshot:
		commit, err = gitx.Snapshot(repo.Dir, base, repo.Paths, out)
	case proto.ScopeFull:
		if len(repo.Paths) > 0 {
			return badRequest{errors.New("paths limit a snapshot or a files task, not a full one")}
		}
		if err = gitx.Full(repo.Dir, base, out); err == nil {
			commit, err = bundleHead(out)
		}
	default:
		return badRequest{fmt.Errorf("unknown scope %q", scope)}
	}
	if err != nil {
		return badRequest{err}
	}
	ref, err := s.node.AddInput(out, RepoBundle)
	if err != nil {
		return err
	}
	for _, in := range nt.Inputs {
		if in.Name == RepoBundle {
			return badRequest{fmt.Errorf("an input is already named %s", RepoBundle)}
		}
	}
	nt.Inputs = append(nt.Inputs, ref)
	nt.Body = withBase(nt.Body, commit)
	return nil
}

// addTreeFiles adds the named files and directories of a work tree as inputs,
// under their paths relative to the repository root.
func (s *Server) addTreeFiles(nt *queue.NewTask, repo RepoArg) error {
	if len(repo.Paths) == 0 {
		return badRequest{errors.New("scope files needs the paths of the files to send")}
	}
	root := filepath.Clean(repo.Dir)
	for _, p := range repo.Paths {
		start := filepath.Join(root, filepath.FromSlash(p))
		if !inside(root, start) {
			return badRequest{fmt.Errorf("the path %q is outside the repository", p)}
		}
		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && d.Name() == ".git":
				return fs.SkipDir
			case !d.Type().IsRegular():
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			ref, err := s.node.AddInput(path, filepath.ToSlash(rel))
			nt.Inputs = append(nt.Inputs, ref)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func inside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) export(_ context.Context, r *http.Request, in DirRequest) (ExportResponse, error) {
	if err := absolute(in.Dir); err != nil {
		return ExportResponse{}, err
	}
	files, err := s.node.ExportOutputs(r.PathValue("id"), in.Dir)
	return ExportResponse{Files: files}, err
}

// fetch brings the task's code result into the owner's repository.
func (s *Server) fetch(ctx context.Context, r *http.Request, in FetchRequest) (FetchResponse, error) {
	id := r.PathValue("id")
	if err := absolute(in.Repo); err != nil {
		return FetchResponse{}, err
	}
	outs, err := s.outputsOf(id)
	if err != nil {
		return FetchResponse{}, err
	}
	var sha string
	for _, o := range outs {
		if o.Name == ResultBundle {
			sha = o.SHA256
		}
	}
	if sha == "" {
		return FetchResponse{}, badRequest{fmt.Errorf("the result of task %s has no %s (a files task returns plain files: use export)", id, ResultBundle)}
	}
	res, err := s.node.OpenOutput(id, sha)
	if err != nil {
		return FetchResponse{}, fmt.Errorf("%w: the result bundle is not on this node (%v)", queue.ErrState, err)
	}
	defer res.Close()
	base := ""
	if f, err := s.node.OpenInput(id, RepoBundle); err == nil {
		defer f.Close()
		base = f.Name()
	} else if t, err := s.node.Queue.Get(id); err == nil {
		u, c := remoteOf(t.Body), baseOf(t.Body)
		if u != "" && c == "" {
			// A tip task pinned no base: the result bundle names the commit it sits on.
			if c, err = bundlePrerequisite(res.Name()); err != nil {
				return FetchResponse{}, badRequest{fmt.Errorf("the base of the result is not known: %w", err)}
			}
		}
		if u != "" {
			// The result sits on the base commit: bring it from the remote if this repository lacks it.
			if err := gitx.FetchRemoteCommit(ctx, in.Repo, u, c, id); err != nil {
				return FetchResponse{}, badRequest{fmt.Errorf("the base commit %s is not in %s and could not be fetched from %s: %w", c[:12], in.Repo, u, err)}
			}
		}
	}
	got, err := gitx.Fetch(in.Repo, base, res.Name(), id)
	if err != nil {
		return FetchResponse{}, badRequest{err}
	}
	return FetchResponse{Ref: got.Ref, Original: got.Original, Replayed: got.Replayed, Note: got.Note}, nil
}

// output sends one output file of the task's current submission, named by
// the query's name, so that the dashboard can show it or save it. Only plain
// text, images, audio, video and PDF get their own type; any other file is
// sent as bytes to save, and nothing is ever sent as a page or a script the
// browser could run (a result is another member's data).
func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.URL.Query().Get("name")
	outs, err := s.outputsOf(id)
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}
	i := slices.IndexFunc(outs, func(o proto.BlobRef) bool { return o.Name == name })
	if i < 0 || name == ResultBundle {
		writeError(w, http.StatusNotFound, fmt.Sprintf("the result of task %s has no file %q", id, name))
		return
	}
	f, err := s.node.OpenOutput(id, outs[i].SHA256)
	if err != nil {
		writeError(w, http.StatusConflict, fmt.Sprintf("the file %q is not on this node (%v)", name, err))
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", previewType(name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	http.ServeContent(w, r, "", time.Time{}, f)
}

// previewType is the type an output is sent with: one the dashboard can show
// safely, or bytes to save.
func previewType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".log", ".md", ".json", ".xml", ".csv", ".tsv", ".yaml", ".yml", ".diff", ".patch", ".out", ".trx":
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

// outputsOf returns the outputs of the task's current submission.
func (s *Server) outputsOf(id string) ([]proto.BlobRef, error) {
	t, err := s.node.Queue.Get(id)
	if err != nil {
		return nil, err
	}
	if t.Submission == nil {
		return nil, fmt.Errorf("%w: task %s has no submission", queue.ErrState, id)
	}
	var sub proto.Submission
	if err := t.Submission.Open(proto.TypeSubmission, &sub); err != nil {
		return nil, err
	}
	return sub.Outputs, nil
}
