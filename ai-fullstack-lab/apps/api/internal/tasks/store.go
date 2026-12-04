package tasks

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"example.com/ai-fullstack-lab/api/internal/api"
)

var (
	ErrNotFound        = errors.New("task not found")
	ErrInvalidStatus   = errors.New("invalid task status")
	ErrInvalidPriority = errors.New("invalid task priority")
)

func validStatus(status api.TaskStatus) bool {
	return status == api.Todo || status == api.Doing || status == api.Done
}

func validPriority(priority api.TaskPriority) bool {
	return priority == api.Low || priority == api.Normal || priority == api.High
}

// Store 面向单个后端进程；更新先落盘，成功后再替换内存快照。
type Store struct {
	mu    sync.RWMutex
	path  string
	items []api.Task
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, items: []api.Task{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	// 先按原始数组元素解析，以便区分“文件中没有 priority 键”（旧数据，迁移为 normal）
	// 与“priority 键存在但值非法”（必须启动失败且不得改写原文件）。
	var rawItems []json.RawMessage
	if err = json.Unmarshal(data, &rawItems); err != nil {
		return nil, err
	}
	if rawItems == nil {
		rawItems = []json.RawMessage{}
	}
	seen := make(map[string]bool, len(rawItems))
	migrated := false
	for index, raw := range rawItems {
		var item api.Task
		if err = json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("stored task %d is invalid: %w", index, err)
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("stored task %d is invalid: %w", index, err)
		}
		if _, hasPriority := fields["priority"]; !hasPriority {
			item.Priority = api.Normal
			migrated = true
		}
		field := ""
		switch {
		case strings.TrimSpace(item.Id) == "":
			field = "id"
		case seen[item.Id]:
			field = "duplicate id"
		case strings.TrimSpace(item.Title) == "" || utf8.RuneCountInString(item.Title) > 120:
			field = "title"
		case !validStatus(item.Status):
			field = "status"
		case !validPriority(item.Priority):
			field = "priority"
		case item.CreatedAt.IsZero():
			field = "createdAt"
		}
		if field != "" {
			return nil, fmt.Errorf("stored task %d has invalid %s", index, field)
		}
		seen[item.Id] = true
		s.items = append(s.items, item)
	}
	// 所有条目校验通过后才把迁移结果原子写回；任何校验失败都在写入前返回，原文件保持不变。
	if migrated {
		if err = s.commit(s.items); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) List() []api.Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]api.Task{}, s.items...)
}

func (s *Store) commit(items []api.Task) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".tasks-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), s.path); err != nil {
		return err
	}
	s.items = items
	return nil
}

// Create 以默认优先级 normal 创建任务，保留既有 Store 调用方式。
func (s *Store) Create(title string) (api.Task, error) {
	return s.CreateWithPriority(title, api.Normal)
}

func (s *Store) CreateWithPriority(title string, priority api.TaskPriority) (api.Task, error) {
	if priority == "" {
		priority = api.Normal
	}
	if !validPriority(priority) {
		return api.Task{}, ErrInvalidPriority
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return api.Task{}, err
	}
	task := api.Task{Id: hex.EncodeToString(id), Title: title, Status: api.Todo, Priority: priority, CreatedAt: time.Now().UTC()}
	next := append(append([]api.Task{}, s.items...), task)
	return task, s.commit(next)
}

// Patch 描述一次更新请求中实际给出的字段；nil 表示该字段本次保持不变。
// 状态与优先级在同一次加锁的读-改-写中合并，并由同一次 commit 落盘，
// 因此不会出现只落一半或两个字段来自不同版本的情况。
type Patch struct {
	Status   *api.TaskStatus
	Priority *api.TaskPriority
}

// Update 仅更新状态并保留既有优先级，保留既有 Store 调用方式。
func (s *Store) Update(id string, status api.TaskStatus) (api.Task, error) {
	return s.UpdatePatch(id, Patch{Status: &status})
}

func (s *Store) UpdatePatch(id string, patch Patch) (api.Task, error) {
	if patch.Status != nil && !validStatus(*patch.Status) {
		return api.Task{}, ErrInvalidStatus
	}
	if patch.Priority != nil && !validPriority(*patch.Priority) {
		return api.Task{}, ErrInvalidPriority
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := append([]api.Task{}, s.items...)
	for index, item := range next {
		if item.Id == id {
			if patch.Status != nil {
				next[index].Status = *patch.Status
			}
			if patch.Priority != nil {
				next[index].Priority = *patch.Priority
			}
			// commit 成功（临时文件 rename 完成）后才替换 s.items；
			// 失败时 next 与内存快照、磁盘文件都保持原样。
			if err := s.commit(next); err != nil {
				return api.Task{}, err
			}
			return next[index], nil
		}
	}
	return api.Task{}, ErrNotFound
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make([]api.Task, 0, len(s.items))
	found := false
	for _, item := range s.items {
		if item.Id == id {
			found = true
		} else {
			next = append(next, item)
		}
	}
	if !found {
		return ErrNotFound
	}
	return s.commit(next)
}
