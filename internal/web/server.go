// Package web serves the RepoHerder dashboard. The UI is server-rendered HTML
// with CSS only: every action is a normal form post, so the app needs no
// JavaScript and no front-end build step.
package web

import (
	"context"
	"embed"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/desynkro/repoherder/internal/config"
	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/store"
)

// Version is shown in the footer. The release build can replace it with
// -ldflags "-X .../internal/web.Version=..."
var Version = "1.1.0"

//go:embed templates/*.html static
var assets embed.FS

// Syncer is the scheduler surface the web layer needs. Keeping it as an
// interface makes the handlers testable without git or the network.
type Syncer interface {
	SyncRepo(ctx context.Context, id string) error
	RequestSync(id string) error
	WithRepoLock(id string, fn func() error) error
}

// Archiver streams a repository checkout as a ZIP download.
type Archiver interface {
	ArchiveZip(ctx context.Context, path string, output io.Writer) error
}

// BranchLister reads the branch names a remote advertises.
type BranchLister interface {
	ListBranches(ctx context.Context, url string) (gitops.BranchList, error)
}

// Server owns the HTTP routes, templates and login state.
type Server struct {
	cfg         config.Config
	store       *store.Store
	sync        Syncer
	archive     Archiver
	branches    BranchLister
	logger      *slog.Logger
	pages       map[string]*template.Template
	static      http.Handler
	sessions    *sessionStore
	limiter     *loginLimiter
	passwordSem chan struct{}
	now         func() time.Time
}

// New creates the web server. Templates are compiled at startup so a broken
// template fails the process instead of one request.
func New(cfg config.Config, st *store.Store, syncer Syncer, archiver Archiver, branches BranchLister, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		panic("repoherder: embedded static files are missing: " + err.Error())
	}
	return &Server{
		cfg:         cfg,
		store:       st,
		sync:        syncer,
		archive:     archiver,
		branches:    branches,
		logger:      logger,
		pages:       parseTemplates(),
		static:      http.FileServer(http.FS(staticFS)),
		sessions:    newSessionStore(),
		limiter:     newLoginLimiter(),
		passwordSem: make(chan struct{}, 2),
		now:         time.Now,
	}
}

// Handler returns the complete HTTP handler. Security headers wrap every
// response, including static files.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /setup", s.handleSetupGet)
	mux.HandleFunc("POST /setup", s.handleSetupPost)
	mux.HandleFunc("GET /login", s.handleLoginGet)
	mux.HandleFunc("POST /login", s.handleLoginPost)
	mux.HandleFunc("POST /logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("POST /theme", s.handleTheme)
	mux.HandleFunc("GET /help", s.requireAuth(s.handleHelp))
	mux.HandleFunc("GET /hosts", s.requireAuth(s.handleHostsGet))
	mux.HandleFunc("POST /hosts", s.requireAuth(s.handleHostsAdd))
	mux.HandleFunc("POST /hosts/remove", s.requireAuth(s.handleHostRemove))
	mux.HandleFunc("GET /password", s.requireAuth(s.handlePasswordGet))
	mux.HandleFunc("POST /password", s.requireAuth(s.handlePasswordPost))
	mux.HandleFunc("GET /api/repos", s.handleRepoFragment)
	mux.HandleFunc("GET /api/folders", s.handleFolderSuggestions)
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("POST /repos", s.requireAuth(s.handleAddRepo))
	mux.HandleFunc("POST /repos/branches", s.requireAuth(s.handleBranchPicker))
	mux.HandleFunc("POST /repos/branches/add", s.requireAuth(s.handleAddBranches))
	mux.HandleFunc("POST /repos/replace", s.requireAuth(s.handleReplaceRepo))
	mux.HandleFunc("POST /repos/sync-all", s.requireAuth(s.handleSyncAll))
	mux.HandleFunc("GET /repos/{id}/delete", s.requireAuth(s.handleDeleteGet))
	mux.HandleFunc("POST /repos/{id}/delete", s.requireAuth(s.handleDeletePost))
	mux.HandleFunc("GET /repos/{id}/download", s.requireAuth(s.handleDownload))
	mux.HandleFunc("POST /repos/{id}/sync", s.requireAuth(s.handleSync))
	mux.HandleFunc("POST /repos/{id}/repair", s.requireAuth(s.handleRepairPost))
	mux.HandleFunc("POST /repos/{id}/edit", s.requireAuth(s.handleEditRepoPost))
	mux.HandleFunc("POST /repos/{id}/pause", s.requireAuth(s.handlePause))
	mux.Handle("GET /static/", http.StripPrefix("/static/", s.static))

	return s.securityHeaders(s.recoverPanics(mux))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		headers.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; img-src 'self' data:; style-src 'self'; script-src 'self'")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Referrer-Policy", "no-referrer")
		headers.Set("Cross-Origin-Opener-Policy", "same-origin")
		headers.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("panic serving request", "method", r.Method, "path", r.URL.Path, "panic", recovered)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func parseTemplates() map[string]*template.Template {
	functions := template.FuncMap{
		"statusLabel": statusLabel,
		"statusClass": statusClass,
		"statusTitle": statusTitle,
		"timeAgo":     timeAgo,
		"formatTime":  formatTime,
		"isoTime":     isoTime,
		"shortCommit": shortCommit,
	}

	pages := make(map[string]*template.Template)
	for _, page := range []string{"index.html", "login.html", "setup.html", "help.html", "hosts.html", "password.html"} {
		tmpl := template.New("layout").Funcs(functions)
		tmpl = template.Must(tmpl.ParseFS(
			assets,
			"templates/layout.html",
			"templates/icons.html",
			"templates/repo-list.html",
			"templates/"+page,
		))
		pages[page] = tmpl
	}
	return pages
}

func statusLabel(status string) string {
	switch status {
	case "queued":
		return "Queued"
	case "cloning":
		return "Cloning"
	case "checking":
		return "Checking"
	case "ok":
		return "Up to date"
	case "updated":
		return "Updated"
	case "dirty":
		return "Local changes"
	case "diverged":
		return "Diverged"
	case "unreachable":
		return "Unreachable"
	case "error":
		return "Error"
	case "paused":
		return "Paused"
	default:
		return "Unknown"
	}
}

func statusTitle(status string) string {
	switch status {
	case "queued":
		return "Waiting for the first clone or the next attempt."
	case "cloning":
		return "The first checkout is being downloaded."
	case "checking":
		return "RepoHerder is checking the remote now."
	case "ok":
		return "The local commit matches the remote at the last check."
	case "updated":
		return "A new remote commit was fast-forwarded at the last check. It becomes Up to date on the next check."
	case "dirty":
		return "The checkout has local changes. RepoHerder fetched but did not overwrite them."
	case "diverged":
		return "Local and remote histories cannot fast-forward. Resolve them by hand."
	case "unreachable":
		return "The remote could not be reached. The last good checkout is kept."
	case "error":
		return "The last check failed. See the message and the server log."
	case "paused":
		return "Scheduled checks are paused. Sync now still works."
	default:
		return "Repository status."
	}
}

func statusClass(status string) string {
	switch status {
	case "ok", "updated", "queued", "cloning", "checking", "dirty", "diverged", "unreachable", "error", "paused":
		return "status-" + status
	default:
		return "status-queued"
	}
}

const timestampLayout = "Jan 2, 3:04 PM"

func formatTime(value time.Time) string {
	if value.IsZero() {
		return "never"
	}
	return value.Local().Format(timestampLayout)
}

func isoTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Format(time.RFC3339)
}

func intervalLabel(value time.Duration) string {
	switch {
	case value%time.Hour == 0:
		return strconv.Itoa(int(value.Hours())) + "h"
	case value%time.Minute == 0:
		return strconv.Itoa(int(value.Minutes())) + "m"
	default:
		return value.String()
	}
}

func timeAgo(value time.Time) string {
	if value.IsZero() {
		return "never"
	}
	delta := time.Since(value)
	if delta < 0 {
		delta = -delta
		return "in " + humanDuration(delta)
	}
	if delta < 10*time.Second {
		return "just now"
	}
	return humanDuration(delta) + " ago"
}

func humanDuration(delta time.Duration) string {
	switch {
	case delta < time.Minute:
		return plural(int(delta.Seconds()), "second")
	case delta < time.Hour:
		return plural(int(delta.Minutes()), "minute")
	case delta < 24*time.Hour:
		return plural(int(delta.Hours()), "hour")
	default:
		return plural(int(delta.Hours()/24), "day")
	}
}

func plural(value int, unit string) string {
	if value == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(value) + " " + unit + "s"
}

func shortCommit(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}
