package web

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/desynkro/repoherder/internal/config"
	"github.com/desynkro/repoherder/internal/gitops"
	"github.com/desynkro/repoherder/internal/giturl"
	"github.com/desynkro/repoherder/internal/scheduler"
	"github.com/desynkro/repoherder/internal/storage"
	"github.com/desynkro/repoherder/internal/store"
)

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleSetupGet(w http.ResponseWriter, r *http.Request) {
	if s.store.AdminHash() != "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	data := s.baseData(r, "Setup")
	data.CSRF = s.ensureCSRFCookie(w, r)
	s.render(w, "setup.html", http.StatusOK, data)
}

func (s *Server) handleSetupPost(w http.ResponseWriter, r *http.Request) {
	if s.store.AdminHash() != "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if !s.checkDoubleCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}

	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	switch {
	case len(password) < 12:
		s.renderSetupError(w, r, "Password must be at least 12 characters.")
		return
	case password != confirm:
		s.renderSetupError(w, r, "The passwords do not match.")
		return
	}

	hash, err := s.hashPassword(password)
	if err != nil {
		s.logger.Error("hash admin password", "error", err)
		s.renderSetupError(w, r, "Could not store the password. Check the server log.")
		return
	}
	if err := s.store.SetAdminHash(hash); err != nil {
		s.logger.Error("store admin password", "error", err)
		s.renderSetupError(w, r, "Could not save the admin account. Check the server log.")
		return
	}

	redirectWith(w, r, "/login", "Admin account created. Log in.", "")
}

func (s *Server) renderSetupError(w http.ResponseWriter, r *http.Request, message string) {
	data := s.baseData(r, "Setup")
	data.CSRF = s.ensureCSRFCookie(w, r)
	data.Error = message
	s.render(w, "setup.html", http.StatusOK, data)
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	if s.store.AdminHash() == "" {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if _, ok := s.sessionFromRequest(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	data := s.baseData(r, "Log in")
	data.CSRF = s.ensureCSRFCookie(w, r)
	s.render(w, "login.html", http.StatusOK, data)
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if s.store.AdminHash() == "" {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if !s.checkDoubleCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return
	}

	key := clientIP(r)
	if !s.limiter.Allowed(key) {
		s.renderLoginError(w, r, "Too many attempts. Try again in 15 minutes.", http.StatusTooManyRequests)
		return
	}

	if !s.verifyPassword(s.store.AdminHash(), r.FormValue("password")) {
		s.limiter.Fail(key)
		s.renderLoginError(w, r, "Incorrect password.", http.StatusUnauthorized)
		return
	}

	s.limiter.Reset(key)
	created := s.sessions.Create(sessionTTL)
	s.setSessionCookie(w, created.Token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) renderLoginError(w http.ResponseWriter, r *http.Request, message string, status int) {
	data := s.baseData(r, "Log in")
	data.CSRF = s.ensureCSRFCookie(w, r)
	data.Error = message
	s.render(w, "login.html", status, data)
}

func (s *Server) handleTheme(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	theme := r.FormValue("theme")
	if theme != "light" && theme != "dark" {
		http.Error(w, "invalid theme", http.StatusBadRequest)
		return
	}
	if !s.themeCSRF(w, r) {
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     themeCookieName,
		Value:    theme,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.SecureCookies,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(themeTTL.Seconds()),
		Expires:  s.now().Add(themeTTL),
	})

	target := r.FormValue("return_to")
	if target == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.ContainsAny(target, "\r\n") {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) themeCSRF(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := s.sessionFromRequest(r); ok {
		if !s.checkSessionCSRF(r) {
			http.Error(w, "invalid CSRF token", http.StatusForbidden)
			return false
		}
		return true
	}
	if !s.checkDoubleCSRF(r) {
		http.Error(w, "invalid CSRF token", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		s.sessions.Delete(cookie.Value)
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if s.store.AdminHash() == "" {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	found, ok := s.sessionFromRequest(r)
	if !ok {
		s.redirectToLogin(w, r)
		return
	}

	sortMode, view := s.repoPrefs(r)
	s.saveRepoPrefs(w, r)

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	data := s.dashboardData(r, found, sortMode, view, query)
	if id := strings.TrimSpace(r.URL.Query().Get("delete")); id != "" {
		repo, ok := s.store.Repo(id)
		if !ok {
			redirectWith(w, r, "/", "", "That repository is no longer tracked.")
			return
		}
		data.Repo = repo
		data.DeleteOpen = true
	} else if id := strings.TrimSpace(r.URL.Query().Get("repair")); id != "" {
		repo, ok := s.store.Repo(id)
		if !ok {
			redirectWith(w, r, "/", "", "That repository is no longer tracked.")
			return
		}
		if repo.Status != "diverged" {
			redirectWith(w, r, "/#repo-"+id, "", "Only diverged repositories can be repaired.")
			return
		}
		data.Repo = repo
		data.RepairOpen = true
	} else if id := strings.TrimSpace(r.URL.Query().Get("edit")); id != "" {
		repo, ok := s.store.Repo(id)
		if !ok {
			redirectWith(w, r, "/", "", "That repository is no longer tracked.")
			return
		}
		data.Repo = repo
		data.EditOpen = true
	}
	s.render(w, "index.html", http.StatusOK, data)
}

// dashboardData builds the full dashboard so the add handler can render it
// with the replace warning on top, without duplicating the page data.
func (s *Server) dashboardData(r *http.Request, found session, sortMode, view, query string) pageData {
	allRepos := s.store.Repos()
	repos := filterRepos(allRepos, query)
	sortRepos(repos, sortMode)

	data := s.baseData(r, "Repositories")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	data.Categories = categoryNames(allRepos)
	data.Repos = repos
	data.Sort = sortMode
	data.View = view
	data.Compact = view == viewCompact
	data.Query = query
	data.Stats = summarizeRepos(allRepos)
	data.RecentRepos = recentRepos(allRepos, 5)
	return data
}

func (s *Server) handlePasswordGet(w http.ResponseWriter, r *http.Request) {
	found, ok := sessionFromContext(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	data := s.baseData(r, "Change password")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	s.render(w, "password.html", http.StatusOK, data)
}

func (s *Server) handlePasswordPost(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	current := r.FormValue("current")
	next := r.FormValue("new")
	confirm := r.FormValue("confirm")

	key := "password:" + clientIP(r)
	if !s.limiter.Allowed(key) {
		s.renderPasswordError(w, r, "Too many attempts. Try again in 15 minutes.", http.StatusTooManyRequests)
		return
	}

	if len(next) < 12 {
		s.renderPasswordError(w, r, "New password must be at least 12 characters.", http.StatusOK)
		return
	}
	if next != confirm {
		s.renderPasswordError(w, r, "The new passwords do not match.", http.StatusOK)
		return
	}
	if !s.verifyPassword(s.store.AdminHash(), current) {
		s.limiter.Fail(key)
		s.renderPasswordError(w, r, "Current password is incorrect.", http.StatusUnauthorized)
		return
	}
	if next == current {
		s.renderPasswordError(w, r, "New password must be different from the current password.", http.StatusOK)
		return
	}
	s.limiter.Reset(key)

	hash, err := s.hashPassword(next)
	if err != nil {
		s.logger.Error("hash new password", "error", err)
		s.renderPasswordError(w, r, "Could not store the new password. Check the server log.", http.StatusInternalServerError)
		return
	}
	if err := s.store.SetAdminHash(hash); err != nil {
		s.logger.Error("store new password", "error", err)
		s.renderPasswordError(w, r, "Could not save the new password. Check the server log.", http.StatusInternalServerError)
		return
	}

	// Rotate every session after a credential change. The current browser gets
	// a fresh cookie so the user does not have to log in again.
	s.sessions.Clear()
	created := s.sessions.Create(sessionTTL)
	s.setSessionCookie(w, created.Token)
	redirectWith(w, r, "/", "Password changed. Other sessions were signed out.", "")
}

func (s *Server) renderPasswordError(w http.ResponseWriter, r *http.Request, message string, status int) {
	found, ok := sessionFromContext(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	data := s.baseData(r, "Change password")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	data.Error = message
	s.render(w, "password.html", status, data)
}

func (s *Server) handleHelp(w http.ResponseWriter, r *http.Request) {
	found, ok := sessionFromContext(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	data := s.baseData(r, "How to use")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	s.render(w, "help.html", http.StatusOK, data)
}

func (s *Server) allowedHosts() []string {
	return giturl.UniqueHosts(s.cfg.AllowedHosts, s.store.CustomHosts())
}

func (s *Server) handleHostsGet(w http.ResponseWriter, r *http.Request) {
	found, ok := sessionFromContext(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	data := s.baseData(r, "Repository hosts")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	data.BuiltInHosts = append([]string(nil), giturl.BuiltInHosts...)
	data.EnvHosts = append([]string(nil), s.cfg.EnvHosts...)
	data.CustomHosts = s.visibleCustomHosts()
	data.AllowPrivateHosts = s.cfg.AllowPrivateHosts
	s.render(w, "hosts.html", http.StatusOK, data)
}

func (s *Server) handleHostsAdd(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}
	if r.FormValue("trust") != "yes" {
		redirectWith(w, r, "/hosts", "", "Tick the trust box before adding a host.")
		return
	}

	host, err := giturl.ValidateHostEntry(r.FormValue("host"), s.cfg.AllowPrivateHosts)
	if err != nil {
		redirectWith(w, r, "/hosts", "", err.Error())
		return
	}
	if err := giturl.ResolveHost(host, s.cfg.AllowPrivateHosts); err != nil {
		redirectWith(w, r, "/hosts", "", err.Error())
		return
	}
	// Adding www.example.com when example.com is already allowed would create
	// two entries for the same place.
	if strings.HasPrefix(host, "www.") {
		short := strings.TrimPrefix(host, "www.")
		if giturl.ContainsHost(short, s.allowedHosts()) {
			host = short
		}
	}
	if giturl.ContainsHost(host, s.allowedHosts()) {
		redirectWith(w, r, "/hosts", "", fmt.Sprintf("%s is already allowed.", host))
		return
	}

	if err := s.store.AddCustomHost(host); err != nil {
		s.logger.Error("add custom host", "host", host, "error", err)
		redirectWith(w, r, "/hosts", "", "Could not save the host. Check the server log.")
		return
	}
	s.logger.Info("custom host added", "host", host, "remote", clientIP(r))
	redirectWith(w, r, "/hosts", fmt.Sprintf("Added %s.", host), "")
}

func (s *Server) handleHostRemove(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	host := strings.ToLower(strings.TrimSpace(r.FormValue("host")))
	if host == "" {
		redirectWith(w, r, "/hosts", "", "Choose a host to remove.")
		return
	}
	if giturl.ContainsHost(host, s.cfg.AllowedHosts) {
		redirectWith(w, r, "/hosts", "", "That host is built in or comes from the environment.")
		return
	}
	removed, err := s.store.RemoveCustomHost(host)
	if err != nil {
		s.logger.Error("remove custom host", "host", host, "error", err)
		redirectWith(w, r, "/hosts", "", "Could not remove the host. Check the server log.")
		return
	}
	if !removed {
		redirectWith(w, r, "/hosts", "", fmt.Sprintf("%s was not found.", host))
		return
	}
	s.logger.Info("custom host removed", "host", host, "remote", clientIP(r))
	redirectWith(w, r, "/hosts", fmt.Sprintf("Removed %s. Existing repositories on it keep syncing.", host), "")
}

func (s *Server) visibleCustomHosts() []string {
	var hosts []string
	for _, host := range s.store.CustomHosts() {
		if giturl.ContainsHost(host, s.cfg.AllowedHosts) {
			continue
		}
		hosts = append(hosts, host)
	}
	return hosts
}

func (s *Server) handleRepoFragment(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionFromRequest(r)
	if !ok {
		http.Error(w, "not logged in", http.StatusUnauthorized)
		return
	}

	sortMode, view := s.repoPrefs(r)
	s.saveRepoPrefs(w, r)

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	allRepos := s.store.Repos()
	repos := filterRepos(allRepos, query)
	sortRepos(repos, sortMode)

	data := s.baseData(r, "Repositories")
	data.LoggedIn = true
	data.CSRF = found.CSRF
	data.Categories = categoryNames(allRepos)
	data.Repos = repos
	data.Sort = sortMode
	data.View = view
	data.Compact = view == viewCompact
	data.Query = query
	data.Stats = summarizeRepos(allRepos)
	data.RecentRepos = recentRepos(allRepos, 5)
	data.RepoTotal = len(allRepos)

	render := func(name string) (string, bool) {
		var fragment bytes.Buffer
		if err := s.pages["index.html"].ExecuteTemplate(&fragment, name, data); err != nil {
			s.logger.Error("render dashboard fragment", "template", name, "error", err)
			http.Error(w, "could not render repositories", http.StatusInternalServerError)
			return "", false
		}
		return fragment.String(), true
	}

	html, ok := render("repoList")
	if !ok {
		return
	}
	statsHTML, ok := render("dashboardStats")
	if !ok {
		return
	}
	healthHTML, ok := render("herdHealthPanel")
	if !ok {
		return
	}
	recentHTML, ok := render("recentPanel")
	if !ok {
		return
	}
	summary, ok := render("dashboardSummary")
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(struct {
		Count      int    `json:"count"`
		HTML       string `json:"html"`
		StatsHTML  string `json:"stats_html"`
		HealthHTML string `json:"health_html"`
		RecentHTML string `json:"recent_html"`
		Summary    string `json:"summary"`
		RepoTotal  int    `json:"repo_total"`
	}{
		Count:      len(repos),
		HTML:       html,
		StatsHTML:  statsHTML,
		HealthHTML: healthHTML,
		RecentHTML: recentHTML,
		Summary:    summary,
		RepoTotal:  len(allRepos),
	})
}

// addForm is the validated result of the Add a repository form. Both the
// normal add and the replace confirmation use it, so the two paths cannot
// disagree about the destination.
type addForm struct {
	URL         string
	Branch      string
	Folder      string
	Category    string
	Root        config.Root
	Subdir      string
	Flat        bool
	IncludeHost bool
	Custom      bool
	Ref         giturl.RepoRef
	Destination string
}

func (s *Server) parseAddForm(r *http.Request) (addForm, string) {
	form, problem := s.parseAddOptions(r)
	if problem != "" {
		return form, problem
	}
	return s.prepareAddForm(form)
}

// parseAddOptions validates the fields shared by the add form, the branch
// picker and the replace flow. It does not choose a folder or a destination.
func (s *Server) parseAddOptions(r *http.Request) (addForm, string) {
	var form addForm
	form.URL = strings.TrimSpace(r.FormValue("url"))
	form.Branch = strings.TrimSpace(r.FormValue("branch"))
	form.Folder = strings.TrimSpace(r.FormValue("folder"))
	form.Category = canonicalCategory(r.FormValue("category"), categoryNames(s.store.Repos()))
	form.Flat = r.FormValue("flat") == "yes"
	form.IncludeHost = r.FormValue("include_host") == "yes"
	form.Custom = r.FormValue("custom_dir") == "yes"

	form.Root = s.cfg.DefaultRoot()
	if form.Custom {
		root, ok := findRoot(s.cfg.Roots, strings.TrimSpace(r.FormValue("root")))
		if !ok {
			return form, "Choose a mounted location for the custom directory."
		}
		form.Root = root
		form.Subdir = strings.TrimSpace(r.FormValue("subdir"))
	}

	if form.Branch != "" && !gitops.ValidBranch(form.Branch) {
		return form, "That branch name contains characters RepoHerder does not allow."
	}

	ref, err := giturl.ParseWithOptions(form.URL, giturl.Options{
		AllowedHosts: s.allowedHosts(),
		AllowPrivate: s.cfg.AllowPrivateHosts,
	})
	if err != nil {
		message := err.Error()
		if strings.Contains(message, "is not supported") {
			message += " Add it under Repository hosts first."
		}
		return form, message
	}
	if err := giturl.ResolveHost(ref.Host, s.cfg.AllowPrivateHosts); err != nil {
		return form, err.Error()
	}
	form.Ref = ref
	form.URL = ref.URL
	return form, ""
}

// prepareAddForm applies the duplicate rules, chooses the checkout folder and
// derives the final destination.
func (s *Server) prepareAddForm(form addForm) (addForm, string) {
	return s.prepareAddFormWith(form, nil)
}

// prepareAddFormWith treats extra repositories as already present. The branch
// picker uses it so branches selected together get distinct folders before any
// of them are saved.
func (s *Server) prepareAddFormWith(form addForm, extra []store.Repo) (addForm, string) {
	existing := append(s.reposForURL(form.URL), extra...)
	if len(existing) > 0 {
		for _, repo := range existing {
			if repo.Branch == form.Branch {
				if form.Branch == "" {
					return form, fmt.Sprintf("%s/%s is already tracked. Set a different branch to add another checkout.", form.Ref.Owner, form.Ref.Name)
				}
				return form, fmt.Sprintf("%s/%s is already tracked on branch %s.", form.Ref.Owner, form.Ref.Name, repo.Branch)
			}
		}
		if form.Branch == "" {
			return form, fmt.Sprintf("%s/%s is already tracked. Set a different branch to add another checkout.", form.Ref.Owner, form.Ref.Name)
		}
		for _, repo := range existing {
			if repo.Branch == "" {
				return form, fmt.Sprintf("%s/%s is still being prepared. Sync it once, then add another branch.", form.Ref.Owner, form.Ref.Name)
			}
		}
		if form.Folder == "" {
			form.Folder = branchFolder(form.Ref.Name, form.Branch)
		}
	}
	if form.Folder == "" {
		form.Folder = form.Ref.Name
	}

	destination, err := storage.SafeJoinLayoutSubdir(form.Root.Path, form.Category, form.Subdir, form.Ref.Host, form.Ref.Owner, form.Folder, form.Flat, form.IncludeHost)
	if err != nil {
		if strings.Contains(err.Error(), "directory") {
			return form, "That custom directory is not allowed."
		}
		return form, err.Error()
	}
	form.Destination = destination
	return form, ""
}

func (s *Server) reposForURL(url string) []store.Repo {
	var matches []store.Repo
	for _, repo := range s.store.Repos() {
		if strings.EqualFold(repo.URL, url) {
			matches = append(matches, repo)
		}
	}
	return matches
}

// branchFolder builds the sibling name for a second branch, for example
// "site-dev" or "site-feature-foo". The branch is reduced to a safe path
// component and the total stays within the folder name limit.
func branchFolder(name, branch string) string {
	slug := branchSlug(branch)
	if slug == "" {
		return name
	}
	limit := 100 - len(slug) - 1
	if limit < 1 {
		limit = 1
	}
	if len(name) > limit {
		name = name[:limit]
	}
	return name + "-" + slug
}

func branchSlug(branch string) string {
	var out strings.Builder
	lastDash := false
	for _, char := range branch {
		allowed := (char >= 'a' && char <= 'z') ||
			(char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') ||
			char == '.' || char == '_' || char == '-'
		if allowed {
			out.WriteRune(char)
			lastDash = false
			continue
		}
		if !lastDash {
			out.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(out.String(), "-._")
	if slug == "" {
		slug = "branch"
	}
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-._")
	}
	return slug
}

func (s *Server) trackedRepo(form addForm) (store.Repo, bool) {
	for _, existing := range s.store.Repos() {
		sameBranch := strings.EqualFold(existing.URL, form.URL) && existing.Branch == form.Branch
		if sameBranch || existing.Path == form.Destination {
			return existing, true
		}
	}
	return store.Repo{}, false
}

func (s *Server) repoFromForm(form addForm) store.Repo {
	now := s.now().UTC()
	folder := form.Folder
	if folder == form.Ref.Name {
		folder = ""
	}
	return store.Repo{
		ID:          newRepoID(),
		URL:         form.URL,
		Host:        form.Ref.Host,
		Owner:       form.Ref.Owner,
		Name:        form.Ref.Name,
		Folder:      folder,
		IncludeHost: form.IncludeHost,
		Category:    form.Category,
		Subdir:      form.Subdir,
		Flat:        form.Flat,
		Branch:      form.Branch,
		Root:        form.Root.Path,
		Path:        form.Destination,
		AddedAt:     now,
		Status:      "queued",
		NextCheckAt: now,
	}
}

func (s *Server) handleAddRepo(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	form, problem := s.parseAddForm(r)
	if problem != "" {
		redirectWith(w, r, "/", "", problem)
		return
	}

	if existing, ok := s.trackedRepo(form); ok {
		if existing.Path == form.Destination && !(strings.EqualFold(existing.URL, form.URL) && existing.Branch == form.Branch) {
			redirectWith(w, r, "/#repo-"+existing.ID, "",
				fmt.Sprintf("That branch produces a checkout name already used by %s/%s. Remove that checkout or use a different branch name.", existing.Owner, existing.Name))
			return
		}
		redirectWith(w, r, "/#repo-"+existing.ID, "",
			fmt.Sprintf("%s/%s is already tracked.", existing.Owner, existing.Name))
		return
	}

	info, err := os.Lstat(form.Destination)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// The destination is free; continue with a normal add.
	case err != nil:
		redirectWith(w, r, "/", "", "Could not inspect the destination: "+err.Error())
		return
	case info.Mode()&os.ModeSymlink != 0:
		redirectWith(w, r, "/", "", "The destination is a symlink. RepoHerder will not replace it.")
		return
	case !info.IsDir():
		redirectWith(w, r, "/", "", "A file already exists at "+form.Destination+". Move or remove it first.")
		return
	default:
		s.renderReplace(w, r, form)
		return
	}

	repo := s.repoFromForm(form)
	if err := s.store.Add(repo); err != nil {
		redirectWith(w, r, "/", "", err.Error())
		return
	}

	if err := s.requestSync(repo.ID); err != nil {
		s.logger.Warn("initial clone not started", "repo", repo.ID, "error", err)
	}
	redirectWith(w, r, "/", fmt.Sprintf("Added %s/%s. Cloning in the background.", repo.Owner, repo.Name), "")
}

func (s *Server) renderReplace(w http.ResponseWriter, r *http.Request, form addForm) {
	found, _ := sessionFromContext(r)
	sortMode, view := s.repoPrefs(r)
	data := s.dashboardData(r, found, sortMode, view, "")
	data.ReplaceOpen = true
	data.ReplacePath = form.Destination
	data.ReplaceBackupName = filepath.Base(form.Destination) + ".bak.<timestamp>"
	data.FormKeepBackup = true
	setAddFormData(&data, form)
	s.render(w, "index.html", http.StatusOK, data)
}

// replaceBackupPath builds a timestamped sibling name for the old folder.
func (s *Server) replaceBackupPath(r *http.Request, destination string) string {
	backup := destination + ".bak." + s.now().In(s.backupLocation(r)).Format("20060102-150405")
	if _, err := os.Lstat(backup); err == nil {
		backup += "-" + randomToken()[:8]
	}
	return backup
}

func (s *Server) handleBranchPicker(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	form, problem := s.parseAddOptions(r)
	if problem != "" {
		redirectWith(w, r, "/", "", problem)
		return
	}
	s.renderBranchPicker(w, r, form, nil, r.FormValue("select_all") == "yes", nil, true)
}

// renderBranchPicker draws the branch list over the dashboard. A nil selected
// map means this is the first view and the default branch is ticked; a non-nil
// map preserves the branches from a previous submission.
func (s *Server) renderBranchPicker(w http.ResponseWriter, r *http.Request, form addForm, selected map[string]bool, selectAll bool, conflicts []string, keep bool) {
	list, err := s.branches.ListBranches(r.Context(), form.URL)
	if err != nil {
		s.logger.Warn("list branches", "url", form.URL, "error", err)
		redirectWith(w, r, "/", "", "Could not list branches: "+err.Error())
		return
	}

	options := s.branchOptions(form.URL, list, selected, selectAll)
	if len(options) == 0 {
		redirectWith(w, r, "/", "", "That repository has no branches to add.")
		return
	}
	sort.SliceStable(options, func(i, j int) bool {
		if options[i].Default != options[j].Default {
			return options[i].Default
		}
		return options[i].Name < options[j].Name
	})

	found, _ := sessionFromContext(r)
	sortMode, view := s.repoPrefs(r)
	data := s.dashboardData(r, found, sortMode, view, "")
	data.BranchesOpen = true
	data.BranchRepo = form.Ref.Owner + "/" + form.Ref.Name
	data.Branches = options
	data.BranchConflicts = conflicts
	data.BranchKeep = keep
	setAddFormData(&data, form)
	s.render(w, "index.html", http.StatusOK, data)
}

func (s *Server) branchOptions(url string, list gitops.BranchList, selected map[string]bool, selectAll bool) []branchOption {
	tracked := make(map[string]bool)
	for _, repo := range s.reposForURL(url) {
		if repo.Branch != "" {
			tracked[repo.Branch] = true
		}
	}

	options := make([]branchOption, 0, len(list.Names))
	for _, name := range list.Names {
		isTracked := tracked[name]
		checked := isTracked
		switch {
		case selectAll && !isTracked:
			checked = true
		case selected != nil:
			checked = checked || selected[name]
		default:
			checked = checked || name == list.Default
		}
		options = append(options, branchOption{
			Name:    name,
			Default: name == list.Default,
			Tracked: isTracked,
			Checked: checked,
		})
	}
	return options
}

type branchCandidate struct {
	form     addForm
	conflict bool
}

func (s *Server) handleAddBranches(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	form, problem := s.parseAddOptions(r)
	if problem != "" {
		redirectWith(w, r, "/", "", problem)
		return
	}

	selected := r.Form["branch"]
	if len(selected) == 0 {
		redirectWith(w, r, "/", "", "Select at least one branch to add.")
		return
	}
	replace := r.FormValue("replace") == "yes"
	keep := r.FormValue("keep_backup") == "yes"

	selectedSet := make(map[string]bool)
	var candidates []branchCandidate
	var pending []store.Repo
	var conflicts []string
	var skipped []string
	seen := make(map[string]bool)
	for _, branch := range selected {
		branch = strings.TrimSpace(branch)
		if branch == "" || seen[branch] {
			continue
		}
		seen[branch] = true
		selectedSet[branch] = true
		if !gitops.ValidBranch(branch) {
			skipped = append(skipped, branch+" (invalid branch name)")
			continue
		}

		candidate := form
		candidate.Branch = branch
		candidate.Folder = ""
		candidate.Destination = ""
		prepared, reason := s.prepareAddFormWith(candidate, pending)
		if reason != "" {
			skipped = append(skipped, branch+" ("+reason+")")
			continue
		}
		if _, ok := s.trackedRepo(prepared); ok {
			skipped = append(skipped, branch+" (already tracked)")
			continue
		}
		pathTaken := false
		for _, other := range pending {
			if other.Path == prepared.Destination {
				pathTaken = true
				break
			}
		}
		if pathTaken {
			skipped = append(skipped, branch+" (checkout name already used)")
			continue
		}

		accepted := false
		info, err := os.Lstat(prepared.Destination)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				skipped = append(skipped, branch+" (destination is not a folder)")
				continue
			}
			candidates = append(candidates, branchCandidate{form: prepared, conflict: true})
			conflicts = append(conflicts, prepared.Destination)
			accepted = true
		case errors.Is(err, fs.ErrNotExist):
			candidates = append(candidates, branchCandidate{form: prepared})
			accepted = true
		default:
			skipped = append(skipped, branch+" ("+err.Error()+")")
		}
		if accepted {
			pending = append(pending, s.repoFromForm(prepared))
		}
	}

	if len(conflicts) > 0 && !replace {
		s.renderBranchPicker(w, r, form, selectedSet, false, conflicts, true)
		return
	}

	added := 0
	replaced := 0
	for _, candidate := range candidates {
		repo := s.repoFromForm(candidate.form)
		if candidate.conflict {
			backup := s.replaceBackupPath(r, candidate.form.Destination)
			if err := os.Rename(candidate.form.Destination, backup); err != nil {
				skipped = append(skipped, candidate.form.Branch+" (could not move the folder aside)")
				continue
			}
			repo.ReplaceBackup = backup
			repo.ReplaceKeep = keep
			replaced++
		}
		if err := s.store.Add(repo); err != nil {
			if repo.ReplaceBackup != "" {
				_ = os.Rename(repo.ReplaceBackup, candidate.form.Destination)
			}
			skipped = append(skipped, candidate.form.Branch+" ("+err.Error()+")")
			continue
		}
		added++
		if err := s.requestSync(repo.ID); err != nil {
			s.logger.Warn("branch clone not started", "repo", repo.ID, "error", err)
		}
	}

	message := "Added " + branchCount(added) + "."
	if replaced > 0 {
		message += " Replaced " + folderCount(replaced) + "."
		if keep {
			message += " Backups kept."
		}
	}
	if added == 0 {
		message = "No branches were added."
	}
	if len(skipped) > 0 {
		message += " Skipped " + summarizeSkipped(skipped) + "."
	}
	if added == 0 {
		redirectWith(w, r, "/", "", message)
		return
	}
	redirectWith(w, r, "/#repositories", message, "")
}

func folderCount(count int) string {
	if count == 1 {
		return "1 existing folder"
	}
	return fmt.Sprintf("%d existing folders", count)
}

func branchCount(count int) string {
	if count == 1 {
		return "1 branch"
	}
	return fmt.Sprintf("%d branches", count)
}

func summarizeSkipped(skipped []string) string {
	const limit = 3
	if len(skipped) <= limit {
		return strings.Join(skipped, ", ")
	}
	return strings.Join(skipped[:limit], ", ") + fmt.Sprintf(", and %d more", len(skipped)-limit)
}

func setAddFormData(data *pageData, form addForm) {
	data.FormURL = form.URL
	data.FormBranch = form.Branch
	data.FormFolder = form.Folder
	data.FormCategory = form.Category
	data.FormRoot = form.Root.Path
	data.FormSubdir = form.Subdir
	data.FormFlat = form.Flat
	data.FormIncludeHost = form.IncludeHost
	data.FormCustom = form.Custom
}

func (s *Server) handleReplaceRepo(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	form, problem := s.parseAddForm(r)
	if problem != "" {
		redirectWith(w, r, "/", "", problem)
		return
	}
	if existing, ok := s.trackedRepo(form); ok {
		if existing.Path == form.Destination && !(strings.EqualFold(existing.URL, form.URL) && existing.Branch == form.Branch) {
			redirectWith(w, r, "/#repo-"+existing.ID, "",
				fmt.Sprintf("That branch produces a checkout name already used by %s/%s. Remove that checkout or use a different branch name.", existing.Owner, existing.Name))
			return
		}
		redirectWith(w, r, "/#repo-"+existing.ID, "",
			fmt.Sprintf("%s/%s is already tracked.", existing.Owner, existing.Name))
		return
	}

	info, err := os.Lstat(form.Destination)
	if err != nil {
		redirectWith(w, r, "/", "", "That folder no longer exists. Try adding the repository again.")
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		redirectWith(w, r, "/", "", "That path is not a directory. RepoHerder will not replace it.")
		return
	}

	keepBackup := r.FormValue("keep_backup") == "yes"
	backup := s.replaceBackupPath(r, form.Destination)
	if err := os.Rename(form.Destination, backup); err != nil {
		redirectWith(w, r, "/", "", "Could not move the existing folder aside: "+err.Error())
		return
	}

	repo := s.repoFromForm(form)
	repo.ReplaceBackup = backup
	repo.ReplaceKeep = keepBackup
	if err := s.store.Add(repo); err != nil {
		_ = os.Rename(backup, form.Destination)
		redirectWith(w, r, "/", "", err.Error())
		return
	}

	if err := s.requestSync(repo.ID); err != nil {
		s.logger.Warn("replacement clone not started", "repo", repo.ID, "error", err)
	}
	message := fmt.Sprintf("Replacing %s/%s. The old folder is kept until the clone succeeds.", repo.Owner, repo.Name)
	if keepBackup {
		message = fmt.Sprintf("Replacing %s/%s. The old folder is kept at %s.", repo.Owner, repo.Name, backup)
	}
	redirectWith(w, r, "/#repo-"+repo.ID, "", message)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	id := r.PathValue("id")
	repo, ok := s.store.Repo(id)
	if !ok {
		http.NotFound(w, r)
		return
	}

	paused := !repo.Paused
	err := s.sync.WithRepoLock(id, func() error {
		current, ok := s.store.Repo(id)
		if !ok {
			return fmt.Errorf("repository is no longer tracked")
		}
		paused = !current.Paused
		_, ok, err := s.store.Update(id, func(repo *store.Repo) {
			repo.Paused = paused
			if !paused {
				// Re-arm the scheduler so a resumed repository is picked up on
				// the next tick instead of waiting for its old, possibly far
				// future, backoff. Pausing never changes NextCheckAt, so the
				// pause itself costs nothing.
				repo.NextCheckAt = s.now().UTC()
			}
		})
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("repository is no longer tracked")
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, scheduler.ErrAlreadySyncing) {
			redirectWith(w, r, "/#repo-"+id, "", "This repository is busy. Try pausing it once the current operation finishes.")
			return
		}
		http.Error(w, "could not update repository", http.StatusInternalServerError)
		return
	}

	message := "Repository resumed."
	if paused {
		message = "Repository paused. Scheduled checks and sync-all skip it; Sync now still works."
	}
	redirectWith(w, r, "/#repo-"+id, message, "")
}

func (s *Server) handleSyncAll(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	count := 0
	busy := 0
	for _, repo := range s.store.Repos() {
		if repo.Paused {
			continue
		}
		count++
		if err := s.requestSync(repo.ID); err != nil {
			count--
			if errors.Is(err, scheduler.ErrAlreadySyncing) {
				busy++
				continue
			}
			s.logger.Warn("sync-all could not start", "repo", repo.ID, "error", err)
		}
	}

	if count == 0 {
		if busy > 0 {
			redirectWith(w, r, "/#repositories", "", fmt.Sprintf("No new syncs started: %d repository is already syncing.", busy))
			return
		}
		redirectWith(w, r, "/#repositories", "No active repositories to sync.", "")
		return
	}
	message := fmt.Sprintf("Sync started for %d repositories.", count)
	if busy > 0 {
		message += fmt.Sprintf(" %d were already syncing.", busy)
	}
	redirectWith(w, r, "/#repositories", message, "")
}

func (s *Server) handleEditRepoPost(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	id := r.PathValue("id")
	category := canonicalCategory(r.FormValue("category"), categoryNames(s.store.Repos()))
	subdir := strings.TrimSpace(r.FormValue("subdir"))
	flat := r.FormValue("flat") == "yes"
	includeHost := r.FormValue("include_host") == "yes"

	var targetPath string
	var moved bool
	err := s.sync.WithRepoLock(id, func() error {
		repo, ok := s.store.Repo(id)
		if !ok {
			return fmt.Errorf("repository is no longer tracked")
		}

		target, err := storage.SafeJoinLayoutSubdir(repo.Root, category, subdir, repo.Host, repo.Owner, repo.FolderName(), flat, includeHost)
		if err != nil {
			return err
		}

		if target != repo.Path {
			if _, err := os.Lstat(target); err == nil {
				return fmt.Errorf("destination already exists: %s", target)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			for _, other := range s.store.Repos() {
				if other.ID != id && other.Path == target {
					return fmt.Errorf("another repository already uses %s", target)
				}
			}

			info, err := os.Lstat(repo.Path)
			if err != nil {
				return fmt.Errorf("current checkout is missing: %w", err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("current checkout is not a folder")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			if err := os.Rename(repo.Path, target); err != nil {
				return fmt.Errorf("move checkout: %w", err)
			}
			targetPath = target
			moved = true
		}

		if _, _, err := s.store.Update(id, func(current *store.Repo) {
			current.Category = category
			current.Subdir = subdir
			current.Flat = flat
			current.IncludeHost = includeHost
			current.Path = target
		}); err != nil {
			if moved {
				_ = os.Rename(target, repo.Path)
			}
			return err
		}
		return nil
	})
	if err != nil {
		redirectWith(w, r, "/#repo-"+id, "", "Could not update repository: "+err.Error())
		return
	}

	message := "Repository settings updated."
	if moved {
		message = fmt.Sprintf("Moved repository to %s.", targetPath)
	}
	redirectWith(w, r, "/#repo-"+id, message, "")
}

func (s *Server) handleRepairPost(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	id := r.PathValue("id")
	keep := r.FormValue("keep_backup") == "yes"
	var backup string
	err := s.sync.WithRepoLock(id, func() error {
		repo, ok := s.store.Repo(id)
		if !ok {
			return fmt.Errorf("repository is no longer tracked")
		}
		if repo.Status != "diverged" {
			return fmt.Errorf("repository is not diverged")
		}
		info, err := os.Lstat(repo.Path)
		if err != nil {
			return fmt.Errorf("checkout is not available: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("checkout is not a folder")
		}

		backup = s.replaceBackupPath(r, repo.Path)
		if err := os.Rename(repo.Path, backup); err != nil {
			return fmt.Errorf("move the old checkout aside: %w", err)
		}
		if _, _, err := s.store.Update(id, func(current *store.Repo) {
			current.Status = "queued"
			current.Message = ""
			current.Failures = 0
			current.NextCheckAt = s.now().UTC()
			current.ReplaceBackup = backup
			current.ReplaceKeep = keep
		}); err != nil {
			_ = os.Rename(backup, repo.Path)
			backup = ""
			return err
		}
		return nil
	})
	if err != nil {
		redirectWith(w, r, "/#repo-"+id, "", "Could not repair: "+err.Error())
		return
	}

	if err := s.requestSync(id); err != nil {
		s.logger.Warn("repair clone not started", "repo", id, "error", err)
	}
	message := "Repairing repository. The old folder is kept as a timestamped backup."
	if !keep {
		message = "Repairing repository. The old folder is removed after a successful clone."
	}
	redirectWith(w, r, "/#repo-"+id, "", message)
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	id := r.PathValue("id")
	if _, ok := s.store.Repo(id); !ok {
		http.NotFound(w, r)
		return
	}

	if err := s.requestSync(id); err != nil {
		if errors.Is(err, scheduler.ErrAlreadySyncing) {
			redirectWith(w, r, "/#repo-"+id, "", "This repository is already syncing.")
			return
		}
		s.logger.Warn("manual sync not started", "repo", id, "error", err)
		redirectWith(w, r, "/#repo-"+id, "", "The server is shutting down; the sync was not started.")
		return
	}
	redirectWith(w, r, "/#repo-"+id, "Sync started.", "")
}

func (s *Server) handleDeleteGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.store.Repo(id); !ok {
		http.NotFound(w, r)
		return
	}
	// Keep old links working, but show the confirmation over the dashboard.
	http.Redirect(w, r, "/?delete="+id, http.StatusSeeOther)
}

func (s *Server) handleDeletePost(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if _, ok := s.checkAuthCSRF(w, r); !ok {
		return
	}

	id := r.PathValue("id")
	repo, ok := s.store.Repo(id)
	if !ok {
		http.NotFound(w, r)
		return
	}

	deleteFiles := r.FormValue("delete_files") == "yes"
	err := s.sync.WithRepoLock(id, func() error {
		// Re-read inside the lock: the record may have changed while waiting
		// for an in-flight sync to finish.
		if _, ok := s.store.Repo(id); !ok {
			return errRepoGone
		}

		if deleteFiles {
			// deleteCheckout re-derives the path from the configured roots and
			// rejects mismatches, symlinks and non-directories. Any refusal
			// aborts the whole request: neither the record nor the disk is
			// touched.
			if err := s.deleteCheckout(repo); err != nil {
				s.logger.Warn("delete checkout refused", "repo", id, "error", err)
				return err
			}
		}

		if _, err := s.store.Remove(id); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errRepoGone) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, scheduler.ErrAlreadySyncing) {
			redirectWith(w, r, "/#repo-"+id, "", "This repository is busy. Delete it once the current operation finishes.")
			return
		}
		// A refused checkout deletion surfaces as an ordinary flash so the
		// confirmation overlay can be retried; nothing was modified.
		redirectWith(w, r, "/#repo-"+id, "", err.Error())
		return
	}

	message := fmt.Sprintf("Removed %s/%s from RepoHerder. The local files were left alone.", repo.Owner, repo.Name)
	if deleteFiles {
		message = fmt.Sprintf("Removed %s/%s and deleted the local checkout.", repo.Owner, repo.Name)
	}
	redirectWith(w, r, "/#repositories", message, "")
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if s.archive == nil {
		http.Error(w, "downloads are not configured", http.StatusServiceUnavailable)
		return
	}

	repo, ok := s.store.Repo(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	path, _, err := s.checkoutPath(repo)
	if err != nil {
		http.Error(w, "download refused: "+err.Error(), http.StatusForbidden)
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		http.Error(w, "checkout is not a directory", http.StatusConflict)
		return
	}

	filename := archiveFilename(repo.Owner+"-"+repo.FolderName()) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")

	if err := s.archive.ArchiveZip(r.Context(), path, w); err != nil {
		// Headers may already be on the wire; log the failure and let the
		// client see the truncated archive rather than corrupting the page.
		s.logger.Warn("download repository", "repo", repo.ID, "error", err)
	}
}

// checkoutPath re-derives the expected path and rejects a state entry whose
// stored path no longer matches its root and repository fields.
func (s *Server) checkoutPath(repo store.Repo) (string, config.Root, error) {
	root, ok := findRoot(s.cfg.Roots, repo.Root)
	if !ok {
		return "", config.Root{}, fmt.Errorf("storage root is not configured")
	}

	expected, err := storage.SafeJoinLayoutSubdir(root.Path, repo.Category, repo.Subdir, repo.Host, repo.Owner, repo.FolderName(), repo.Flat, repo.IncludeHost)
	if err != nil {
		return "", config.Root{}, err
	}

	// Older versions put the custom subdirectory before the category. Accept
	// that stored path so downloads and deletes keep working until the
	// repository is edited and moved to the new order.
	legacy := ""
	if base, legacyErr := storage.SafeSubdir(root.Path, repo.Subdir); legacyErr == nil {
		if path, pathErr := storage.SafeJoinLayout(base, repo.Category, repo.Host, repo.Owner, repo.FolderName(), repo.Flat, repo.IncludeHost); pathErr == nil {
			legacy = path
		}
	}
	stored := filepath.Clean(repo.Path)
	if stored != filepath.Clean(expected) && (legacy == "" || stored != filepath.Clean(legacy)) {
		return "", config.Root{}, fmt.Errorf("stored path does not match the repository")
	}
	return repo.Path, root, nil
}

func archiveFilename(value string) string {
	var b strings.Builder
	for _, char := range value {
		switch {
		case char >= 'a' && char <= 'z',
			char >= 'A' && char <= 'Z',
			char >= '0' && char <= '9',
			char == '-', char == '_', char == '.':
			b.WriteRune(char)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "repository"
	}
	return b.String()
}

// deleteCheckout removes a checkout only when the stored path still matches the
// configured root and the repo fields. A tampered state file cannot point this
// at an arbitrary directory.
func (s *Server) deleteCheckout(repo store.Repo) error {
	path, root, err := s.checkoutPath(repo)
	if err != nil {
		return fmt.Errorf("refusing to delete: %w", err)
	}

	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect checkout: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete a symlink")
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to delete a non-directory")
	}

	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("delete checkout: %w", err)
	}
	removeEmptyParents(path, root.Path)
	return nil
}

func removeEmptyParents(path, root string) {
	parent := filepath.Dir(path)
	prefix := root + string(os.PathSeparator)
	for parent != root && strings.HasPrefix(parent, prefix) {
		if err := os.Remove(parent); err != nil {
			return
		}
		parent = filepath.Dir(parent)
	}
}

// errRepoGone marks a repository that disappeared between the start of a
// request and the moment its per-repository lock was acquired.
var errRepoGone = errors.New("repository is no longer tracked")

// requestSync asks the scheduler to check a repository in the background. The
// scheduler performs the same per-repository lock admission synchronously, so
// an ErrAlreadySyncing answer is an explicit refusal the caller can show the
// user instead of letting two git processes race the same directory.
func (s *Server) requestSync(id string) error {
	return s.sync.RequestSync(id)
}

func findRoot(roots []config.Root, path string) (config.Root, bool) {
	if strings.TrimSpace(path) == "" {
		if len(roots) == 0 {
			return config.Root{}, false
		}
		return roots[0], true
	}
	for _, root := range roots {
		if root.Path == path {
			return root, true
		}
	}
	return config.Root{}, false
}

func newRepoID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("repoherder: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(raw[:])
}
