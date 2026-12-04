/*
Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fakefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type FileSystem interface {
	Stat(name string) (os.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]os.DirEntry, error)
}

// MutableFileSystem is a FileSystem whose contents can be changed between and
// during reads. It exists so tests can deterministically reproduce a config
// directory that is replaced while a refresh round is reading it.
type MutableFileSystem interface {
	FileSystem
	// SetFiles replaces the whole filesystem contents atomically from the
	// caller's point of view.
	SetFiles(files []File)
}

// DefaultFS implements FileSystem using the local disk
type DefaultFS struct{}

func (DefaultFS) Stat(name string) (os.FileInfo, error) {
	return os.Stat(name)
}
func (DefaultFS) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(name)
}
func (DefaultFS) ReadDir(name string) ([]os.DirEntry, error) {
	return os.ReadDir(name)
}

type File struct {
	Name    string
	Path    string
	Content string
}

// StringFS holds a slice of files
type StringFS struct {
	Files []File
}

func (fs StringFS) Stat(name string) (os.FileInfo, error) {
	f := NewFileInfo()

	for _, file := range fs.Files {
		if strings.EqualFold(file.Name, name) {
			f.name = name
			f.size = int64(len([]byte(file.Content)))
			break
		}
	}

	return f, nil
}
func (fs StringFS) ReadFile(name string) ([]byte, error) {
	for _, file := range fs.Files {
		if strings.EqualFold(filepath.Join(file.Path, file.Name), name) {
			return []byte(file.Content), nil
		}
	}

	return nil, &os.PathError{
		Op:   "open",
		Path: name,
		Err:  errors.New("errno 2"), // errno 2 is ENOENT, since the file shouldn't exist
	}
}
func (fs StringFS) ReadDir(name string) ([]os.DirEntry, error) {
	var entries []os.DirEntry

	for _, file := range fs.Files {
		f := NewFileInfo()
		f.name = file.Name
		f.size = int64(len([]byte(file.Content)))
		entries = append(entries, f)
	}

	return entries, nil
}

// NotExistFS will always return os.ErrNotExist type errors from calls to Stat
type NotExistFS struct{}

func (NotExistFS) Stat(name string) (os.FileInfo, error) {
	return nil, os.ErrNotExist
}
func (NotExistFS) ReadFile(name string) ([]byte, error) {
	return []byte{},
		&os.PathError{
			Op:   "open",
			Path: name,
			Err:  errors.New("errno 2"), // errno 2 is ENOENT, since the file shouldn't exist
		}
}
func (NotExistFS) ReadDir(name string) ([]os.DirEntry, error) {
	return []os.DirEntry{},
		&os.PathError{
			Op:   "open",
			Path: name,
			Err:  errors.New("errno 2"), // errno 2 is ENOENT, since the dir shouldn't exist
		}
}

// FileInfo implements the os.FileInfo and os.DirEntry interface
type FileInfo struct {
	name    string
	size    int64
	mode    os.FileMode
	modTime time.Time
	isDir   bool
	sys     interface{}
}

func (f *FileInfo) Name() string               { return f.name }
func (f *FileInfo) Size() int64                { return f.size }
func (f *FileInfo) Mode() os.FileMode          { return f.mode }
func (f *FileInfo) ModTime() time.Time         { return f.modTime }
func (f *FileInfo) IsDir() bool                { return f.isDir }
func (f *FileInfo) Sys() interface{}           { return f.sys }
func (f *FileInfo) Type() os.FileMode          { return f.mode }
func (f *FileInfo) Info() (os.FileInfo, error) { return f, nil }

func NewFileInfo() *FileInfo {
	return &FileInfo{
		name:    "",
		size:    0,
		mode:    os.FileMode(0777),
		modTime: time.Time{}, // just use zero time
		isDir:   false,
		sys:     nil,
	}
}

// MutatingFS is a thread-safe in-memory FileSystem whose contents can be
// replaced atomically at any time, including from hooks that fire in the middle
// of a refresh round. Every replacement gets a new, monotonically increasing
// modification time, so replacing a file with same-sized content is still
// visible as a change. It never touches the real disk.
type MutatingFS struct {
	mu         sync.Mutex
	files      []File
	version    int64
	readDirCnt int

	// Hooks, if set, run while no internal lock is held, so a hook may call
	// SetFiles. They make mid-read directory mutations deterministic in tests.
	BeforeReadDir  func(name string)
	AfterReadDir   func(name string)
	BeforeReadFile func(name string)
}

// SetFiles atomically replaces the filesystem contents and bumps the version
// used as the entries' modification time.
func (fs *MutatingFS) SetFiles(files []File) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	copied := make([]File, len(files))
	copy(copied, files)
	fs.files = copied
	fs.version++
}

// ReadDirCount returns how many times ReadDir has been called, which lets tests
// count snapshot attempts.
func (fs *MutatingFS) ReadDirCount() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.readDirCnt
}

// FilesCopy returns a copy of the current files so tests can trigger a version
// bump (a new modification-time view) without changing the contents themselves.
func (fs *MutatingFS) FilesCopy() []File {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	copied := make([]File, len(fs.files))
	copy(copied, fs.files)
	return copied
}

func (fs *MutatingFS) Stat(name string) (os.FileInfo, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, file := range fs.files {
		if strings.EqualFold(filepath.Join(file.Path, file.Name), name) {
			return fs.fileInfo(file), nil
		}
	}
	return nil, &os.PathError{Op: "stat", Path: name, Err: errors.New("errno 2")}
}

func (fs *MutatingFS) ReadFile(name string) ([]byte, error) {
	if fs.BeforeReadFile != nil {
		fs.BeforeReadFile(name)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, file := range fs.files {
		if strings.EqualFold(filepath.Join(file.Path, file.Name), name) {
			return []byte(file.Content), nil
		}
	}
	return nil, &os.PathError{
		Op:   "open",
		Path: name,
		Err:  errors.New("errno 2"), // errno 2 is ENOENT, since the file shouldn't exist
	}
}

func (fs *MutatingFS) ReadDir(name string) ([]os.DirEntry, error) {
	if fs.BeforeReadDir != nil {
		fs.BeforeReadDir(name)
	}
	fs.mu.Lock()
	files := make([]File, len(fs.files))
	copy(files, fs.files)
	version := fs.version
	fs.readDirCnt++
	fs.mu.Unlock()
	if fs.AfterReadDir != nil {
		fs.AfterReadDir(name)
	}

	var entries []os.DirEntry
	for _, file := range files {
		if file.Path != name {
			continue
		}
		f := NewFileInfo()
		f.name = file.Name
		f.size = int64(len([]byte(file.Content)))
		f.modTime = time.Unix(version, 0)
		entries = append(entries, f)
	}
	return entries, nil
}

// fileInfo builds FileInfo for a file at the current version. Caller holds mu.
func (fs *MutatingFS) fileInfo(file File) *FileInfo {
	f := NewFileInfo()
	f.name = file.Name
	f.size = int64(len([]byte(file.Content)))
	f.modTime = time.Unix(fs.version, 0)
	return f
}
