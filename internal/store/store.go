// Package store persists the repository list and its current status. The file
// is small on purpose: RepoHerder does not need a database server, and keeping
// everything in one JSON file makes backups and inspection simple.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	stateVersion = 1
	stateFile    = "state.json"
	backupFile   = "state.json.bak"
	tempFile     = "state.json.tmp"
)

// State is the complete persisted application state.
type State struct {
	Version           int      `json:"version"`
	AdminPasswordHash string   `json:"admin_password_hash,omitempty"`
	CustomHosts       []string `json:"custom_hosts,omitempty"`
	Repos             []Repo   `json:"repos"`
}

// Repo is one tracked repository.
type Repo struct {
	ID            string    `json:"id"`
	URL           string    `json:"url"`
	Host          string    `json:"host,omitempty"`
	Owner         string    `json:"owner"`
	Name          string    `json:"name"`
	IncludeHost   bool      `json:"include_host,omitempty"`
	Category      string    `json:"category,omitempty"`
	Subdir        string    `json:"subdir,omitempty"`
	Flat          bool      `json:"flat,omitempty"`
	Branch        string    `json:"branch"`
	Folder        string    `json:"folder,omitempty"`
	Root          string    `json:"root"`
	Path          string    `json:"path"`
	AddedAt       time.Time `json:"added_at"`
	LastCheckedAt time.Time `json:"last_checked_at"`
	LastUpdatedAt time.Time `json:"last_updated_at"`
	LastCommit    string    `json:"last_commit"`
	LastCommitAt  time.Time `json:"last_commit_at"`
	Status        string    `json:"status"`
	Message       string    `json:"message"`
	Failures      int       `json:"failures"`
	NextCheckAt   time.Time `json:"next_check_at"`
	Paused        bool      `json:"paused"`

	// ReplaceBackup is the folder moved aside while a replacement clone runs.
	// It is cleared after the clone succeeds or the old folder is restored.
	ReplaceBackup string `json:"replace_backup,omitempty"`
	// ReplaceKeep keeps the backup after a successful replacement clone.
	ReplaceKeep bool `json:"replace_keep,omitempty"`
}

// FolderName is the last path component for this checkout. Older entries have
// no Folder and use the repository name unchanged.
func (r Repo) FolderName() string {
	if r.Folder != "" {
		return r.Folder
	}
	return r.Name
}

// Store serializes access to the state file.
type Store struct {
	mu         sync.RWMutex
	dir        string
	statePath  string
	backupPath string
	tempPath   string
	state      State
}

// Open loads the state file in dir, creating a fresh one if this is the first
// run. A missing state file can be restored from the last backup. A corrupt
// state file is an error rather than a silent reset.
func Open(dir string) (*Store, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	s := &Store{
		dir:        absolute,
		statePath:  filepath.Join(absolute, stateFile),
		backupPath: filepath.Join(absolute, backupFile),
		tempPath:   filepath.Join(absolute, tempFile),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return s.loadBackupOrCreate()
	}
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}

	if err := json.Unmarshal(raw, &s.state); err != nil {
		return fmt.Errorf("state file is corrupt: %w", err)
	}
	if err := validateVersion(s.state.Version); err != nil {
		return err
	}
	if s.state.Version == 0 {
		s.state.Version = stateVersion
	}
	if s.state.Repos == nil {
		s.state.Repos = []Repo{}
	}
	return nil
}

func (s *Store) loadBackupOrCreate() error {
	raw, err := os.ReadFile(s.backupPath)
	if errors.Is(err, fs.ErrNotExist) {
		s.state = State{Version: stateVersion, Repos: []Repo{}}
		return s.saveLocked(s.state)
	}
	if err != nil {
		return fmt.Errorf("read state backup: %w", err)
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return fmt.Errorf("state backup is corrupt: %w", err)
	}
	if err := validateVersion(s.state.Version); err != nil {
		return err
	}
	if s.state.Version == 0 {
		s.state.Version = stateVersion
	}
	if s.state.Repos == nil {
		s.state.Repos = []Repo{}
	}
	if err := s.saveLocked(s.state); err != nil {
		return fmt.Errorf("restore state backup: %w", err)
	}
	return nil
}

func validateVersion(version int) error {
	if version == 0 {
		return nil
	}
	if version != stateVersion {
		return fmt.Errorf("unsupported state version %d", version)
	}
	return nil
}

// Snapshot returns a copy that the caller may read without holding a lock.
func (s *Store) Snapshot() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneState(s.state)
}

// Repos returns a copy of the repository list.
func (s *Store) Repos() []Repo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneRepos(s.state.Repos)
}

// CustomHosts returns the hosts added through the web UI.
func (s *Store) CustomHosts() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.state.CustomHosts...)
}

// AddCustomHost adds one host. Adding the same host twice is a no-op.
func (s *Store) AddCustomHost(host string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return fmt.Errorf("host is empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	for _, existing := range next.CustomHosts {
		if strings.EqualFold(existing, host) {
			return nil
		}
	}
	next.CustomHosts = append(next.CustomHosts, host)
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

// RemoveCustomHost removes one host. It reports whether the host was present.
func (s *Store) RemoveCustomHost(host string) (bool, error) {
	host = strings.ToLower(strings.TrimSpace(host))

	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	found := false
	filtered := next.CustomHosts[:0]
	for _, existing := range next.CustomHosts {
		if strings.EqualFold(existing, host) {
			found = true
			continue
		}
		filtered = append(filtered, existing)
	}
	if !found {
		return false, nil
	}
	next.CustomHosts = filtered
	if err := s.saveLocked(next); err != nil {
		return false, err
	}
	s.state = next
	return true, nil
}

// Repo returns one repository by ID.
func (s *Store) Repo(id string) (Repo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, repo := range s.state.Repos {
		if repo.ID == id {
			return repo, true
		}
	}
	return Repo{}, false
}

// Add appends a repository after checking IDs, URLs and paths for duplicates.
func (s *Store) Add(repo Repo) error {
	if repo.ID == "" || repo.URL == "" || repo.Path == "" {
		return fmt.Errorf("repository id, URL and path are required")
	}
	if repo.AddedAt.IsZero() {
		repo.AddedAt = time.Now().UTC()
	}
	if repo.Status == "" {
		repo.Status = "queued"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	for _, existing := range next.Repos {
		if existing.ID == repo.ID {
			return fmt.Errorf("repository id %q already exists", repo.ID)
		}
		if strings.EqualFold(existing.URL, repo.URL) && existing.Branch == repo.Branch {
			return fmt.Errorf("repository URL %q and branch %q are already tracked", repo.URL, repo.Branch)
		}
		if existing.Path == repo.Path {
			return fmt.Errorf("repository path %q is already tracked", repo.Path)
		}
	}
	next.Repos = append(next.Repos, repo)
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

// Update changes one repository in place and persists the result. Unknown IDs
// return false and leave the store untouched.
func (s *Store) Update(id string, fn func(*Repo)) (Repo, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	for i := range next.Repos {
		if next.Repos[i].ID != id {
			continue
		}
		fn(&next.Repos[i])
		if err := s.saveLocked(next); err != nil {
			return Repo{}, false, err
		}
		s.state = next
		return next.Repos[i], true, nil
	}
	return Repo{}, false, nil
}

// Remove forgets a repository. It does not touch the checkout on disk.
func (s *Store) Remove(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	found := false
	filtered := next.Repos[:0]
	for _, repo := range next.Repos {
		if repo.ID == id {
			found = true
			continue
		}
		filtered = append(filtered, repo)
	}
	if !found {
		return false, nil
	}
	next.Repos = filtered
	if err := s.saveLocked(next); err != nil {
		return false, err
	}
	s.state = next
	return true, nil
}

// AdminHash returns the stored password hash, or an empty string before setup.
func (s *Store) AdminHash() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.AdminPasswordHash
}

// SetAdminHash stores the password hash used by the web UI.
func (s *Store) SetAdminHash(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneState(s.state)
	next.AdminPasswordHash = hash
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

func (s *Store) saveLocked(next State) error {
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	raw = append(raw, '\n')

	if err := writeFileSynced(s.tempPath, raw); err != nil {
		return fmt.Errorf("write state: %w", err)
	}

	if old, readErr := os.ReadFile(s.statePath); readErr == nil {
		if err := writeFileSynced(s.backupPath, old); err != nil {
			_ = os.Remove(s.tempPath)
			return fmt.Errorf("write state backup: %w", err)
		}
	} else if !errors.Is(readErr, fs.ErrNotExist) {
		_ = os.Remove(s.tempPath)
		return fmt.Errorf("read old state: %w", readErr)
	}

	if err := os.Rename(s.tempPath, s.statePath); err != nil {
		_ = os.Remove(s.tempPath)
		return fmt.Errorf("replace state: %w", err)
	}
	return nil
}

func writeFileSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func cloneState(state State) State {
	state.Repos = cloneRepos(state.Repos)
	state.CustomHosts = append([]string(nil), state.CustomHosts...)
	return state
}

func cloneRepos(repos []Repo) []Repo {
	if repos == nil {
		return []Repo{}
	}
	out := make([]Repo, len(repos))
	copy(out, repos)
	return out
}
