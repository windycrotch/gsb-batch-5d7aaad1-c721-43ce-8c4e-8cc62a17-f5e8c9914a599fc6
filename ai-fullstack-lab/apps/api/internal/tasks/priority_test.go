package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"example.com/ai-fullstack-lab/api/internal/api"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"
)

// validateResponseAgainstContract 与 handler_test.go 的 call 使用同一套 OpenAPI
// 响应校验，但返回 error 而不是 Fatal，便于在并发 worker 中使用。
func validateResponseAgainstContract(t *testing.T, req *http.Request, res *httptest.ResponseRecorder) error {
	t.Helper()
	spec, err := api.GetSwagger()
	if err != nil {
		return err
	}
	spec.Servers = nil
	router, err := gorillamux.NewRouter(spec)
	if err != nil {
		return err
	}
	route, params, err := router.FindRoute(req)
	if err != nil {
		return err
	}
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route},
		Status:                 res.Code,
		Header:                 res.Header(),
	}
	input.SetBodyBytes(res.Body.Bytes())
	return openapi3filter.ValidateResponse(context.Background(), input)
}

// 旧 JSON 文件完全没有 priority 键：启动不得拒绝，内存按 normal 处理，
// 并且迁移结果要原子写回文件；再次打开幂等、不再改写。
func TestPriorityMigrationFromLegacyFile(t *testing.T) {
	const legacy = `[
  {"id":"legacy-1","title":"历史任务A","status":"doing","createdAt":"2025-01-01T00:00:00Z"},
  {"id":"legacy-2","title":"历史任务B","status":"todo","createdAt":"2025-01-02T00:00:00Z"}
]`
	path := filepath.Join(t.TempDir(), "tasks.json")
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatalf("legacy file without priority must start: %v", err)
	}
	items := store.List()
	if len(items) != 2 {
		t.Fatalf("want 2 legacy tasks, got %d", len(items))
	}
	for _, item := range items {
		if item.Priority != api.Normal {
			t.Fatalf("legacy task %s priority = %q, want normal", item.Id, item.Priority)
		}
	}
	if items[0].Status != api.Doing || items[1].Status != api.Todo {
		t.Fatalf("legacy status changed during migration: %+v", items)
	}

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted []api.Task
	if err := json.Unmarshal(written, &persisted); err != nil {
		t.Fatal(err)
	}
	if len(persisted) != 2 || persisted[0].Priority != api.Normal || persisted[1].Priority != api.Normal {
		t.Fatalf("migration was not persisted to disk: %s", written)
	}
	if !bytes.Contains(written, []byte(`"priority": "normal"`)) {
		t.Fatalf("migrated file does not contain priority field: %s", written)
	}

	firstWrite := append([]byte{}, written...)
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.List()[0].Priority != api.Normal {
		t.Fatal("migrated priority lost on second open")
	}
	secondWrite, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstWrite, secondWrite) {
		t.Fatal("migration reopen rewrote an already-migrated file")
	}
}

// priority 键存在但值非法（含空串、null、数字、错误枚举，以及与合法旧数据混排）
// 时，Open 必须失败，并且原文件一个字节都不能被改动。
func TestInvalidPriorityAtStartupKeepsOriginalFile(t *testing.T) {
	cases := map[string]string{
		"bad_enum":     `[{"id":"b1","title":"任务","status":"todo","priority":"urgent","createdAt":"2025-01-01T00:00:00Z"}]`,
		"wrong_case":   `[{"id":"b2","title":"任务","status":"todo","priority":"HIGH","createdAt":"2025-01-01T00:00:00Z"}]`,
		"empty_string": `[{"id":"b3","title":"任务","status":"todo","priority":"","createdAt":"2025-01-01T00:00:00Z"}]`,
		"null_value":   `[{"id":"b4","title":"任务","status":"todo","priority":null,"createdAt":"2025-01-01T00:00:00Z"}]`,
		"number":       `[{"id":"b5","title":"任务","status":"todo","priority":42,"createdAt":"2025-01-01T00:00:00Z"}]`,
		"mixed_legacy": `[{"id":"legacy","title":"旧任务","status":"doing","createdAt":"2025-01-01T00:00:00Z"},{"id":"bad","title":"坏任务","status":"todo","priority":"urgent","createdAt":"2025-01-02T00:00:00Z"}]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tasks.json")
			original := []byte(body)
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(path); err == nil {
				t.Fatal("invalid priority file was accepted at startup")
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("failed startup modified the original file\nbefore: %s\nafter:  %s", original, after)
			}
		})
	}
}

func TestCreatePriorityDefaultsAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.CreateWithPriority("指定高优先级", api.High)
	if err != nil {
		t.Fatal(err)
	}
	if created.Priority != api.High || created.Status != api.Todo {
		t.Fatalf("unexpected created task: %+v", created)
	}
	def, err := store.Create("默认优先级")
	if err != nil {
		t.Fatal(err)
	}
	if def.Priority != api.Normal {
		t.Fatalf("Create without priority = %q, want normal", def.Priority)
	}
	if _, err := store.CreateWithPriority("非法", api.TaskPriority("urgent")); !errors.Is(err, ErrInvalidPriority) {
		t.Fatalf("invalid create priority error = %v, want ErrInvalidPriority", err)
	}
	// 校验发生在任何写入之前：非法创建不得追加任务，磁盘上仍是此前两条。
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	items := reopened.List()
	if len(items) != 2 || items[0].Priority != api.High || items[1].Priority != api.Normal {
		t.Fatalf("persisted priorities diverged: %+v", items)
	}
}

// Store 层：状态与优先级可以分别更新且互不覆盖；每次修改后重启读取都与内存一致。
func TestStorePatchUpdatesFieldsIndependently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateWithPriority("独立字段", api.High)
	if err != nil {
		t.Fatal(err)
	}

	doing := api.Doing
	got, err := store.UpdatePatch(task.Id, Patch{Status: &doing})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != api.Doing || got.Priority != api.High {
		t.Fatalf("status-only patch clobbered priority: %+v", got)
	}

	low := api.Low
	got, err = store.UpdatePatch(task.Id, Patch{Priority: &low})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != api.Doing || got.Priority != api.Low {
		t.Fatalf("priority-only patch clobbered status: %+v", got)
	}

	done := api.Done
	high := api.High
	got, err = store.UpdatePatch(task.Id, Patch{Status: &done, Priority: &high})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != api.Done || got.Priority != api.High {
		t.Fatalf("combined patch failed: %+v", got)
	}

	// 既有 Update(id, status) 签名仍然可用，且只改状态、保留优先级。
	got, err = store.Update(task.Id, api.Todo)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != api.Todo || got.Priority != api.High {
		t.Fatalf("legacy Update wrapper changed priority: %+v", got)
	}

	if _, err := store.UpdatePatch("missing-id", Patch{Priority: &low}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id error = %v, want ErrNotFound", err)
	}
	badPriority := api.TaskPriority("urgent")
	if _, err := store.UpdatePatch(task.Id, Patch{Priority: &badPriority}); !errors.Is(err, ErrInvalidPriority) {
		t.Fatalf("bad priority error = %v", err)
	}
	badStatus := api.TaskStatus("invalid")
	if _, err := store.UpdatePatch(task.Id, Patch{Status: &badStatus}); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("bad status error = %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	items := reopened.List()
	if len(items) != 1 || items[0].Status != api.Todo || items[0].Priority != api.High {
		t.Fatalf("final persisted state wrong: %+v", items)
	}
	if !reflect.DeepEqual(store.List(), reopened.List()) {
		t.Fatal("memory snapshot differs from reopened disk snapshot")
	}
}

// HTTP 层：创建可指定优先级、默认 normal；PATCH 三种字段组合的响应都是落盘后的版本，
// 且每个响应都通过 OpenAPI 响应校验；重启后磁盘内容与最后一次响应一致。
func TestHTTPPriorityCreateAndIndependentUpdates(t *testing.T) {
	store, handler := setup(t)

	hi := call(t, handler, "POST", "/api/v1/tasks", `{"title":"高优先级","priority":"high"}`, 201)
	var high api.Task
	if err := json.Unmarshal(hi.Body.Bytes(), &high); err != nil {
		t.Fatal(err)
	}
	if high.Priority != api.High {
		t.Fatalf("create priority = %q", high.Priority)
	}
	def := call(t, handler, "POST", "/api/v1/tasks", `{"title":"默认优先级"}`, 201)
	var plain api.Task
	if err := json.Unmarshal(def.Body.Bytes(), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Priority != api.Normal {
		t.Fatalf("default priority = %q, want normal", plain.Priority)
	}

	path := "/api/v1/tasks/" + high.Id

	afterStatus := call(t, handler, "PATCH", path, `{"status":"doing"}`, 200)
	var statusTask api.Task
	if err := json.Unmarshal(afterStatus.Body.Bytes(), &statusTask); err != nil {
		t.Fatal(err)
	}
	if statusTask.Status != api.Doing || statusTask.Priority != api.High {
		t.Fatalf("status-only update clobbered priority: %+v", statusTask)
	}
	// 响应版本必须就是随后从磁盘重新打开读到的版本。
	reopened, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if disk := reopened.List(); len(disk) == 0 || disk[0].Id != high.Id ||
		disk[0].Status != statusTask.Status || disk[0].Priority != statusTask.Priority {
		t.Fatalf("response is not the persisted version: response=%+v disk=%+v", statusTask, disk)
	}

	afterPriority := call(t, handler, "PATCH", path, `{"priority":"low"}`, 200)
	var priorityTask api.Task
	if err := json.Unmarshal(afterPriority.Body.Bytes(), &priorityTask); err != nil {
		t.Fatal(err)
	}
	if priorityTask.Status != api.Doing || priorityTask.Priority != api.Low {
		t.Fatalf("priority-only update clobbered status: %+v", priorityTask)
	}

	afterBoth := call(t, handler, "PATCH", path, `{"status":"done","priority":"high"}`, 200)
	var bothTask api.Task
	if err := json.Unmarshal(afterBoth.Body.Bytes(), &bothTask); err != nil {
		t.Fatal(err)
	}
	if bothTask.Status != api.Done || bothTask.Priority != api.High {
		t.Fatalf("combined update failed: %+v", bothTask)
	}

	final, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	list := final.List()
	if len(list) != 2 {
		t.Fatalf("want 2 tasks, got %d", len(list))
	}
	byID := map[string]api.Task{}
	for _, item := range list {
		byID[item.Id] = item
	}
	wantHigh := byID[high.Id]
	if wantHigh.Status != api.Done || wantHigh.Priority != api.High {
		t.Fatalf("persisted high task wrong: %+v", wantHigh)
	}
	if byID[plain.Id].Priority != api.Normal || byID[plain.Id].Status != api.Todo {
		t.Fatalf("default task changed: %+v", byID[plain.Id])
	}
}

func TestHTTPPriorityValidationRejectsBadInput(t *testing.T) {
	store, handler := setup(t)
	created := call(t, handler, "POST", "/api/v1/tasks", `{"title":"可更新"}`, 201)
	var task api.Task
	if err := json.Unmarshal(created.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/tasks/" + task.Id

	for _, body := range []string{
		`{"title":"x","priority":"urgent"}`,
		`{"title":"x","priority":"HIGH"}`,
		`{"title":"x","priority":""}`,
		`{"title":"x","priority":1}`,
		`{"title":"x","priority":{"level":1}}`,
	} {
		t.Run("create_"+body, func(t *testing.T) {
			call(t, handler, "POST", "/api/v1/tasks", body, 400)
		})
	}
	for _, body := range []string{
		`{"priority":"urgent"}`,
		`{"priority":"HIGH"}`,
		`{"priority":""}`,
		`{"status":"invalid"}`,
		`{}`,
		`{"status":"todo","priority":"low","extra":true}`,
	} {
		t.Run("patch_"+body, func(t *testing.T) {
			call(t, handler, "PATCH", path, body, 400)
		})
	}

	if len(store.List()) != 1 {
		t.Fatalf("rejected creates leaked tasks: %+v", store.List())
	}
	reopened, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.List()[0]
	if got.Id != task.Id || got.Status != api.Todo || got.Priority != api.Normal {
		t.Fatalf("rejected updates mutated stored task: %+v", got)
	}
}

// 多个请求并发修改同一任务的不同字段：最终磁盘内容必须与内存快照逐字节一致，
// 所有成功响应合法且其 (status,priority) 组合都真实出现过，重启后状态不回退。
func TestConcurrentSameTaskFieldPatchesConverge(t *testing.T) {
	store, handler := setup(t)
	created := call(t, handler, "POST", "/api/v1/tasks", `{"title":"并发同一任务"}`, 201)
	var task api.Task
	if err := json.Unmarshal(created.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/tasks/" + task.Id

	statuses := []api.TaskStatus{api.Todo, api.Doing, api.Done}
	priorities := []api.TaskPriority{api.Low, api.Normal, api.High}
	const requests = 48

	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	responses := make([]api.Task, 0, requests)

	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			var body string
			switch index % 4 {
			case 0:
				body = fmt.Sprintf(`{"status":%q}`, statuses[index%len(statuses)])
			case 1:
				body = fmt.Sprintf(`{"priority":%q}`, priorities[index%len(priorities)])
			case 2:
				body = fmt.Sprintf(`{"status":%q,"priority":%q}`, statuses[(index+1)%len(statuses)], priorities[(index+2)%len(priorities)])
			default:
				body = fmt.Sprintf(`{"priority":%q}`, priorities[(index*2)%len(priorities)])
			}
			req := httptest.NewRequest(http.MethodPatch, path, bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)

			mu.Lock()
			defer mu.Unlock()
			if res.Code != http.StatusOK {
				failures = append(failures, fmt.Sprintf("%s -> %d: %s", body, res.Code, res.Body.String()))
				return
			}
			if err := validateResponseAgainstContract(t, req, res); err != nil {
				failures = append(failures, fmt.Sprintf("response violates contract for %s: %v", body, err))
				return
			}
			var got api.Task
			if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
				failures = append(failures, err.Error())
				return
			}
			if !validStatus(got.Status) || !validPriority(got.Priority) {
				failures = append(failures, fmt.Sprintf("response has invalid fields: %+v", got))
				return
			}
			responses = append(responses, got)
		}(i)
	}
	wg.Wait()

	if len(failures) != 0 {
		t.Fatalf("concurrent updates failed:\n%s", joinLines(failures))
	}
	if len(responses) != requests {
		t.Fatalf("successful responses = %d, want %d", len(responses), requests)
	}

	final := store.List()
	if len(final) != 1 || final[0].Id != task.Id {
		t.Fatalf("unexpected memory snapshot: %+v", final)
	}
	memoryJSON, err := json.MarshalIndent(final, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	diskJSON, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(diskJSON, memoryJSON) {
		t.Fatalf("disk content diverged from memory snapshot\ndisk:\n%s\nmemory:\n%s", diskJSON, memoryJSON)
	}

	reopened, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	diskTask := reopened.List()[0]
	if diskTask.Status != final[0].Status || diskTask.Priority != final[0].Priority {
		t.Fatalf("restart rolled back: disk=%+v memory=%+v", diskTask, final[0])
	}

	finalKey := fmt.Sprintf("%s|%s|%s", final[0].Id, final[0].Status, final[0].Priority)
	seenFinal := false
	for _, got := range responses {
		if fmt.Sprintf("%s|%s|%s", got.Id, got.Status, got.Priority) == finalKey {
			seenFinal = true
			break
		}
	}
	if !seenFinal {
		t.Fatalf("final converged state %s was never returned by a successful response", finalKey)
	}
}

// Store 层并发：同一任务的状态/优先级补丁与内存、磁盘保持一致（配合 -race）。
func TestStoreConcurrentPatchesOnSameTask(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "tasks.json"))
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateWithPriority("并发存储任务", api.Normal)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []api.TaskStatus{api.Todo, api.Doing, api.Done}
	priorities := []api.TaskPriority{api.Low, api.Normal, api.High}

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			if index%2 == 0 {
				status := statuses[index%len(statuses)]
				if _, err := store.UpdatePatch(task.Id, Patch{Status: &status}); err != nil {
					t.Errorf("status patch %d: %v", index, err)
				}
			} else {
				priority := priorities[index%len(priorities)]
				if _, err := store.UpdatePatch(task.Id, Patch{Priority: &priority}); err != nil {
					t.Errorf("priority patch %d: %v", index, err)
				}
			}
		}(i)
	}
	wg.Wait()

	final := store.List()
	memoryJSON, err := json.MarshalIndent(final, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	diskJSON, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(diskJSON, memoryJSON) {
		t.Fatal("concurrent store writes left disk different from memory")
	}
	reopened, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	disk := reopened.List()[0]
	mem := final[0]
	if disk.Status != mem.Status || disk.Priority != mem.Priority {
		t.Fatalf("disk=%s/%s memory=%s/%s", disk.Status, disk.Priority, mem.Status, mem.Priority)
	}
}

// 落盘失败必须让该次 HTTP 请求返回 500，且内存与磁盘中的既有任务都保持失败前快照。
func TestPriorityWriteFailureReturns500AndRollsBack(t *testing.T) {
	originalPath := filepath.Join(t.TempDir(), "tasks.json")
	store, err := Open(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(store)
	if err != nil {
		t.Fatal(err)
	}
	created := call(t, handler, "POST", "/api/v1/tasks", `{"title":"已保存","priority":"high"}`, 201)
	var task api.Task
	if err := json.Unmarshal(created.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	before := store.List()
	if len(before) != 1 || before[0].Priority != api.High {
		t.Fatalf("setup snapshot wrong: %+v", before)
	}

	// 让后续落盘确定性失败：路径的父目录位置被一个普通文件占据，MkdirAll 必然报错。
	blocker := filepath.Join(t.TempDir(), "blocker-file")
	if err := os.WriteFile(blocker, []byte("blocking"), 0600); err != nil {
		t.Fatal(err)
	}
	store.path = filepath.Join(blocker, "tasks.json")

	failedCreate := call(t, handler, "POST", "/api/v1/tasks", `{"title":"保存失败","priority":"low"}`, 500)
	var errBody api.Error
	if err := json.Unmarshal(failedCreate.Body.Bytes(), &errBody); err != nil {
		t.Fatal(err)
	}
	if errBody.Code != "internal_error" {
		t.Fatalf("500 error code = %q, want internal_error", errBody.Code)
	}
	path := "/api/v1/tasks/" + task.Id
	call(t, handler, "PATCH", path, `{"priority":"low"}`, 500)
	call(t, handler, "PATCH", path, `{"status":"done"}`, 500)
	call(t, handler, "PATCH", path, `{"status":"done","priority":"low"}`, 500)

	if !reflect.DeepEqual(store.List(), before) {
		t.Fatalf("failed writes changed memory\nbefore=%+v\nafter=%+v", before, store.List())
	}
	reopened, err := Open(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reopened.List(), before) {
		t.Fatalf("failed writes changed disk snapshot\nbefore=%+v\ndisk=%+v", before, reopened.List())
	}
	diskBytes, err := os.ReadFile(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk []api.Task
	if err := json.Unmarshal(diskBytes, &onDisk); err != nil {
		t.Fatal(err)
	}
	if len(onDisk) != 1 || onDisk[0].Id != task.Id || onDisk[0].Status != api.Todo || onDisk[0].Priority != api.High {
		t.Fatalf("original file must keep the last successful version: %s", diskBytes)
	}
}

// rename 失败（目标是一个已存在目录）时，优先级补丁同样回滚且不留临时文件。
func TestPatchRenameFailureRollsBackPriority(t *testing.T) {
	originalPath := filepath.Join(t.TempDir(), "tasks.json")
	store, err := Open(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateWithPriority("保留原任务", api.High)
	if err != nil {
		t.Fatal(err)
	}
	before := store.List()

	blockedDir := filepath.Join(t.TempDir(), "existing-directory")
	if err := os.Mkdir(blockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	store.path = blockedDir // 临时文件可写，但 rename 到目录路径必然失败。

	low := api.Low
	if _, err := store.UpdatePatch(task.Id, Patch{Priority: &low}); err == nil {
		t.Fatal("expected rename failure for priority patch")
	}
	done := api.Done
	if _, err := store.UpdatePatch(task.Id, Patch{Status: &done, Priority: &low}); err == nil {
		t.Fatal("expected rename failure for combined patch")
	}
	if _, err := store.Update(task.Id, api.Done); err == nil {
		t.Fatal("expected rename failure for status update")
	}

	if !reflect.DeepEqual(store.List(), before) {
		t.Fatal("failed patch changed memory")
	}
	reopened, err := Open(originalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reopened.List(), before) {
		t.Fatal("failed patch changed disk snapshot")
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(blockedDir), ".tasks-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("failed write left temporary files: %s", leftovers)
	}
}

// 模拟服务重启：用同一数据文件重新 Open 并装配新 handler，列表必须与停机前
// 最后一次成功的列表响应语义完全一致，最后一次成功 PATCH 的任务也必须在其中。
func TestRestartReadsLastSuccessfulResponse(t *testing.T) {
	store, handler := setup(t)

	first := call(t, handler, "POST", "/api/v1/tasks", `{"title":"重启保留一","priority":"high"}`, 201)
	var t1 api.Task
	if err := json.Unmarshal(first.Body.Bytes(), &t1); err != nil {
		t.Fatal(err)
	}
	second := call(t, handler, "POST", "/api/v1/tasks", `{"title":"重启保留二","priority":"low"}`, 201)
	var t2 api.Task
	if err := json.Unmarshal(second.Body.Bytes(), &t2); err != nil {
		t.Fatal(err)
	}

	lastPatch := call(t, handler, "PATCH", "/api/v1/tasks/"+t1.Id, `{"status":"doing","priority":"normal"}`, 200)
	var lastT1 api.Task
	if err := json.Unmarshal(lastPatch.Body.Bytes(), &lastT1); err != nil {
		t.Fatal(err)
	}
	call(t, handler, "PATCH", "/api/v1/tasks/"+t2.Id, `{"status":"done"}`, 200)

	// 停机前最后一次成功的列表响应。
	lastList := call(t, handler, "GET", "/api/v1/tasks", "", 200)
	var before []api.Task
	if err := json.Unmarshal(lastList.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}

	// 重启进程：重新读取文件、重新装配 handler。
	restarted, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	restartedHandler, err := NewHandler(restarted)
	if err != nil {
		t.Fatal(err)
	}
	afterList := call(t, restartedHandler, "GET", "/api/v1/tasks", "", 200)
	var after []api.Task
	if err := json.Unmarshal(afterList.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("after restart list differs from last successful response\nbefore=%s\nafter=%s", lastList.Body.String(), afterList.Body.String())
	}
	for _, item := range after {
		if item.Id == lastT1.Id {
			if !reflect.DeepEqual(item, lastT1) {
				t.Fatalf("last successful patch task not preserved across restart: response=%+v restarted=%+v", lastT1, item)
			}
		}
	}
}

func joinLines(lines []string) string {
	out := ""
	for _, line := range lines {
		out += line + "\n"
	}
	return out
}
