/*
Copyright 2022-2025 The nagare media authors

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

package svc_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	gwsvc "github.com/nagare-media/engine/internal/gateway-nbmp/svc"
	"github.com/nagare-media/engine/pkg/apis/meta"
	nbmpsvcv2 "github.com/nagare-media/engine/pkg/nbmp/svc/v2"
	"github.com/nagare-media/models.go/base"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

const testNamespace = "test-namespace"

var testScheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(enginev1.AddToScheme(testScheme))
}

// ---------------------------------------------------------------------------
// Test WDD builders
// ---------------------------------------------------------------------------

type wddTask struct {
	id       string
	instance string
	fn       string // e.g. "ClusterFunction/data-copy"; empty leaves FunctionRef unset
	config   map[string]string
}

func (t wddTask) instanceOrID() string {
	if t.instance != "" {
		return t.instance
	}
	return t.id
}

// buildWDD constructs a minimal but converter-valid WDD whose connection map
// is the chain  src -> task[0] -> task[1] -> ...  so that the converter
// produces exactly one Engine Task per wddTask, named by wddTask.id.
func buildWDD(workflowID, humanName, description string, tasks []wddTask) *nbmpv2.Workflow {
	w := &nbmpv2.Workflow{
		General: nbmpv2.General{
			ID:          workflowID,
			Name:        humanName,
			Description: description,
		},
		Input: nbmpv2.Input{
			MediaParameters: []nbmpv2.MediaParameter{{
				StreamID:         "src",
				Name:             "src",
				Protocol:         "http",
				Mode:             ptr.To(nbmpv2.PullMediaAccessMode),
				CachingServerURL: base.URI("https://example.invalid/media/input.ts"),
			}},
		},
	}

	for _, t := range tasks {
		fr := nbmpv2.FunctionRestriction{Instance: t.instanceOrID()}
		if t.fn != "" {
			fr.General = &nbmpv2.General{ID: t.fn}
		}
		if len(t.config) > 0 {
			params := make([]nbmpv2.Parameter, 0, len(t.config))
			for k, v := range t.config {
				params = append(params, nbmpv2.Parameter{
					Name:     k,
					Datatype: nbmpv2.StringDatatype,
					Values: []nbmpv2.ParameterValue{
						&nbmpv2.StringParameterValue{Restrictions: []string{v}},
					},
				})
			}
			fr.Configuration = &nbmpv2.Configuration{Parameters: params}
		}
		w.Processing.FunctionRestrictions = append(w.Processing.FunctionRestrictions, fr)
	}

	prevID := "src"
	for i, t := range tasks {
		cm := nbmpv2.ConnectionMapping{
			ConnectionID: fmt.Sprintf("conn-%s-to-%s", prevID, t.id),
			To: nbmpv2.ConnectionMappingPort{
				ID:       t.id,
				Instance: t.instanceOrID(),
				PortName: "in",
			},
		}
		if i == 0 {
			// "src" is a workflow input, so no function instance is needed.
			cm.From = nbmpv2.ConnectionMappingPort{ID: "src"}
		} else {
			cm.From = nbmpv2.ConnectionMappingPort{
				ID:       prevID,
				Instance: tasks[i-1].instanceOrID(),
				PortName: "out",
			}
		}
		w.Processing.ConnectionMap = append(w.Processing.ConnectionMap, cm)
		prevID = t.id
	}

	return w
}

// wddTaskIDs extracts the task IDs visible in a (possibly retrieved) WDD.
// Task identity is represented both by connection-map endpoint IDs and by
// function-restriction instances (the reverse converter emits one FR per
// Task, including port-less seeded Tasks). The synthetic workflow input
// "src" is excluded.
func wddTaskIDs(w *nbmpv2.Workflow) []string {
	seen := map[string]struct{}{}
	var ids []string
	add := func(id string) {
		if id == "" || id == "src" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, fr := range w.Processing.FunctionRestrictions {
		add(fr.Instance)
	}
	for _, cm := range w.Processing.ConnectionMap {
		add(cm.From.ID)
		add(cm.To.ID)
	}
	sort.Strings(ids)
	return ids
}

// ---------------------------------------------------------------------------
// Scriptable Kubernetes client (failure injection + synchronization)
// ---------------------------------------------------------------------------

var errInjectedFailure = errors.New("test: injected Kubernetes API failure")

type scriptedClient struct {
	client.Client

	getHook    func(ctx context.Context, key client.ObjectKey, obj client.Object) error
	listHook   func(ctx context.Context, list client.ObjectList) error
	createHook func(ctx context.Context, obj client.Object) error
	updateHook func(ctx context.Context, obj client.Object) error
	deleteHook func(ctx context.Context, obj client.Object) error
}

func (c *scriptedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.getHook != nil {
		if err := c.getHook(ctx, key, obj); err != nil {
			return err
		}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *scriptedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.listHook != nil {
		if err := c.listHook(ctx, list); err != nil {
			return err
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *scriptedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.createHook != nil {
		if err := c.createHook(ctx, obj); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *scriptedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.updateHook != nil {
		if err := c.updateHook(ctx, obj); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *scriptedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if c.deleteHook != nil {
		if err := c.deleteHook(ctx, obj); err != nil {
			return err
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func newTestService(t *testing.T, objs ...client.Object) (nbmpsvcv2.WorkflowService, *scriptedClient, client.Client) {
	t.Helper()
	raw := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(objs...).
		Build()
	sc := &scriptedClient{Client: raw}
	cfg := &enginev1.GatewayNBMPWorkflowServiceConfig{
		Kubernetes: enginev1.GatewayNBMPWorkflowServiceKubernetesConfig{
			Namespace:       testNamespace,
			GPUResourceName: enginev1.NVIDIA_GPU,
		},
	}
	svc := gwsvc.NewWorkflowService(cfg, sc)
	return svc, sc, raw
}

// ---------------------------------------------------------------------------
// Logical cluster state signature (excludes server-assigned RV/UID/timestamps)
// ---------------------------------------------------------------------------

type taskState struct {
	Name        string
	Labels      map[string]string
	WorkflowRef string
	FunctionRef string
	Config      map[string]string
	InputPorts  []string
	OutputPorts []string
}

type workflowState struct {
	Name             string
	HumanName        string
	HumanDescription string
	Deleting         bool
	Finalizers       []string
}

type clusterState struct {
	Workflows []workflowState
	Tasks     []taskState
}

func collectCluster(t *testing.T, c client.Client) clusterState {
	t.Helper()
	ctx := context.Background()

	wfList := &enginev1.WorkflowList{}
	if err := c.List(ctx, wfList); err != nil {
		t.Fatalf("list workflows: %v", err)
	}
	taskList := &enginev1.TaskList{}
	if err := c.List(ctx, taskList); err != nil {
		t.Fatalf("list tasks: %v", err)
	}

	st := clusterState{}
	for i := range wfList.Items {
		w := &wfList.Items[i]
		ws := workflowState{
			Name:             w.Name,
			HumanName:        derefStr(w.Spec.HumanReadable != nil && w.Spec.HumanReadable.Name != nil, w.Spec.HumanReadable.Name),
			HumanDescription: derefStr(w.Spec.HumanReadable != nil && w.Spec.HumanReadable.Description != nil, w.Spec.HumanReadable.Description),
			Deleting:         !w.DeletionTimestamp.IsZero(),
			Finalizers:       append([]string(nil), w.Finalizers...),
		}
		st.Workflows = append(st.Workflows, ws)
	}
	sort.Slice(st.Workflows, func(i, j int) bool { return st.Workflows[i].Name < st.Workflows[j].Name })

	for i := range taskList.Items {
		tk := &taskList.Items[i]
		ts := taskState{
			Name:        tk.Name,
			Labels:      cloneStringMap(tk.Labels),
			WorkflowRef: tk.Spec.WorkflowRef.Name,
			Config:      cloneStringMap(tk.Spec.Config),
		}
		if tk.Spec.FunctionRef != nil {
			ts.FunctionRef = tk.Spec.FunctionRef.Kind + "/" + tk.Spec.FunctionRef.Name
		}
		for _, p := range tk.Spec.InputPorts {
			ts.InputPorts = append(ts.InputPorts, p.ID)
		}
		for _, p := range tk.Spec.OutputPorts {
			ts.OutputPorts = append(ts.OutputPorts, p.ID)
		}
		sort.Strings(ts.InputPorts)
		sort.Strings(ts.OutputPorts)
		st.Tasks = append(st.Tasks, ts)
	}
	sort.Slice(st.Tasks, func(i, j int) bool { return st.Tasks[i].Name < st.Tasks[j].Name })
	return st
}

func derefStr(ok bool, p *string) string {
	if ok && p != nil {
		return *p
	}
	return ""
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func assertClusterState(t *testing.T, want, got clusterState) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("cluster state mismatch\nwant: %#v\ngot:  %#v", want, got)
	}
}

func taskNames(st clusterState) []string {
	names := make([]string, 0, len(st.Tasks))
	for _, t := range st.Tasks {
		names = append(names, t.Name)
	}
	return names
}

func mustRetrieve(t *testing.T, svc nbmpsvcv2.WorkflowService, id string) *nbmpv2.Workflow {
	t.Helper()
	w := &nbmpv2.Workflow{General: nbmpv2.General{ID: id}}
	if err := svc.Retrieve(context.Background(), w); err != nil {
		t.Fatalf("retrieve workflow %q: %v", id, err)
	}
	return w
}

// ---------------------------------------------------------------------------
// Tests: happy path convergence and retry idempotency
// ---------------------------------------------------------------------------

func TestUpdate_SuccessConvergesToNewDescription(t *testing.T) {
	svc, _, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-converge"

	oldWDD := buildWDD(id, "old name", "old desc", []wddTask{
		{id: "t-a", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "old-a"}},
		{id: "t-b", fn: "ClusterFunction/data-copy"},
	})
	if err := svc.Create(ctx, oldWDD); err != nil {
		t.Fatalf("create old workflow: %v", err)
	}

	newWDD := buildWDD(id, "new name", "new desc", []wddTask{
		// t-a kept but with changed configuration
		{id: "t-a", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "new-a", "extra": "x"}},
		// t-b removed; t-c and t-d added
		{id: "t-c", fn: "ClusterFunction/media-encode", config: map[string]string{"bitrate": "500"}},
		{id: "t-d", fn: "ClusterFunction/data-discard"},
	})
	if err := svc.Update(ctx, newWDD); err != nil {
		t.Fatalf("update workflow: %v", err)
	}

	st := collectCluster(t, raw)
	if got := taskNames(st); !reflect.DeepEqual(got, []string{"t-a", "t-c", "t-d"}) {
		t.Fatalf("task set after update = %v, want [t-a t-c t-d]", got)
	}
	if len(st.Workflows) != 1 {
		t.Fatalf("expected exactly 1 workflow, got %d", len(st.Workflows))
	}
	wf := st.Workflows[0]
	if wf.HumanName != "new name" || wf.HumanDescription != "new desc" {
		t.Fatalf("workflow spec not updated: %+v", wf)
	}

	byName := map[string]taskState{}
	for _, tk := range st.Tasks {
		byName[tk.Name] = tk
	}
	for _, name := range []string{"t-a", "t-c", "t-d"} {
		tk := byName[name]
		if tk.WorkflowRef != id {
			t.Errorf("task %s WorkflowRef = %q, want %q (affiliation must not change)", name, tk.WorkflowRef, id)
		}
		if tk.Labels[enginev1.WorkflowNameLabel] != id {
			t.Errorf("task %s label %s = %q, want %q", name, enginev1.WorkflowNameLabel, tk.Labels[enginev1.WorkflowNameLabel], id)
		}
		if tk.Labels[enginev1.WorkflowNamespaceLabel] != testNamespace {
			t.Errorf("task %s label %s = %q, want %q", name, enginev1.WorkflowNamespaceLabel, tk.Labels[enginev1.WorkflowNamespaceLabel], testNamespace)
		}
	}
	if got := byName["t-a"].Config["k"]; got != "new-a" {
		t.Errorf("t-a config k = %q, want new-a", got)
	}
	if got := byName["t-c"].FunctionRef; got != "ClusterFunction/media-encode" {
		t.Errorf("t-c FunctionRef = %q", got)
	}

	// the document returned by Update (via Retrieve) must describe the new state
	if ids := wddTaskIDs(newWDD); !reflect.DeepEqual(ids, []string{"t-a", "t-c", "t-d"}) {
		t.Fatalf("updated WDD task ids = %v, want [t-a t-c t-d]", ids)
	}
	got := mustRetrieve(t, svc, id)
	if ids := wddTaskIDs(got); !reflect.DeepEqual(ids, []string{"t-a", "t-c", "t-d"}) {
		t.Fatalf("GET WDD task ids = %v, want [t-a t-c t-d]", ids)
	}
	if got.General.Name != "new name" {
		t.Fatalf("GET WDD name = %q, want new name", got.General.Name)
	}
}

func TestUpdate_RetrySameWDD_IsConvergentAndIdempotent(t *testing.T) {
	svc, _, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-retry"

	if err := svc.Create(ctx, buildWDD(id, "v0", "", []wddTask{{id: "old-1"}})); err != nil {
		t.Fatalf("create: %v", err)
	}

	desiredTasks := []wddTask{
		{id: "a", fn: "ClusterFunction/data-copy", config: map[string]string{"v": "1"}},
		{id: "b", fn: "ClusterFunction/data-copy"},
		{id: "c", fn: "ClusterFunction/data-discard"},
	}
	first := buildWDD(id, "stable", "same document", desiredTasks)
	if err := svc.Update(ctx, first); err != nil {
		t.Fatalf("first update: %v", err)
	}
	sigFirst := collectCluster(t, raw)
	if names := taskNames(sigFirst); !reflect.DeepEqual(names, []string{"a", "b", "c"}) {
		t.Fatalf("first update tasks = %v", names)
	}

	// Retry the same WDD three times; the logical cluster state must not
	// accumulate or delete anything.
	for i := 0; i < 3; i++ {
		retry := buildWDD(id, "stable", "same document", desiredTasks)
		if err := svc.Update(ctx, retry); err != nil {
			t.Fatalf("retry %d update: %v", i+1, err)
		}
		sig := collectCluster(t, raw)
		if !reflect.DeepEqual(sig, sigFirst) {
			t.Fatalf("retry %d changed logical state\nwant: %#v\ngot:  %#v", i+1, sigFirst, sig)
		}
		if names := taskNames(sig); len(names) != 3 {
			t.Fatalf("retry %d task count = %d (%v), want exactly 3", i+1, len(names), names)
		}
		if ids := wddTaskIDs(retry); !reflect.DeepEqual(ids, []string{"a", "b", "c"}) {
			t.Fatalf("retry %d response ids = %v", i+1, ids)
		}
	}
}

func TestUpdate_ShrinkToZeroTasksRemovesAll(t *testing.T) {
	svc, _, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-empty"

	if err := svc.Create(ctx, buildWDD(id, "with tasks", "", []wddTask{
		{id: "x"}, {id: "y"},
	})); err != nil {
		t.Fatalf("create: %v", err)
	}

	empty := buildWDD(id, "no tasks", "", nil)
	if err := svc.Update(ctx, empty); err != nil {
		t.Fatalf("update to empty: %v", err)
	}
	st := collectCluster(t, raw)
	if len(st.Tasks) != 0 {
		t.Fatalf("expected no tasks after shrinking to zero, got %v", taskNames(st))
	}
	if st.Workflows[0].HumanName != "no tasks" {
		t.Fatalf("workflow name = %q", st.Workflows[0].HumanName)
	}
}

// ---------------------------------------------------------------------------
// Tests: failure atomicity + rollback + retry consistency
// ---------------------------------------------------------------------------

func TestUpdate_FailureAtEveryPhase_RestoresSnapshotAndRetryConverges(t *testing.T) {
	const id = "wf-atomic"

	oldTasks := []wddTask{
		{id: "t-a", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "old-a"}},
		{id: "t-b", fn: "ClusterFunction/data-copy"},
		{id: "t-c", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "old-c"}},
	}
	newTasks := []wddTask{
		{id: "t-a", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "new-a"}},
		// t-b is removed
		{id: "t-c", fn: "ClusterFunction/data-copy", config: map[string]string{"k": "new-c"}},
		{id: "t-d", fn: "ClusterFunction/media-encode"}, // added
	}

	cases := []struct {
		name   string
		inject func(sc *scriptedClient)
	}{
		{
			name: "failure deleting obsolete task t-b",
			inject: func(sc *scriptedClient) {
				sc.deleteHook = func(_ context.Context, obj client.Object) error {
					if tk, ok := obj.(*enginev1.Task); ok && tk.Name == "t-b" {
						return errInjectedFailure
					}
					return nil
				}
			},
		},
		{
			name: "failure creating new task t-d",
			inject: func(sc *scriptedClient) {
				sc.createHook = func(_ context.Context, obj client.Object) error {
					if tk, ok := obj.(*enginev1.Task); ok && tk.Name == "t-d" {
						return errInjectedFailure
					}
					return nil
				}
			},
		},
		{
			name: "failure updating kept task t-c",
			inject: func(sc *scriptedClient) {
				sc.updateHook = func(_ context.Context, obj client.Object) error {
					if tk, ok := obj.(*enginev1.Task); ok && tk.Name == "t-c" {
						return errInjectedFailure
					}
					return nil
				}
			},
		},
		{
			name: "failure committing workflow root",
			inject: func(sc *scriptedClient) {
				sc.updateHook = func(_ context.Context, obj client.Object) error {
					if wf, ok := obj.(*enginev1.Workflow); ok && wf.Name == id {
						return errInjectedFailure
					}
					return nil
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, sc, raw := newTestService(t)
			ctx := context.Background()

			// Establish the complete pre-update state with a healthy client.
			if err := svc.Create(ctx, buildWDD(id, "old name", "old desc", oldTasks)); err != nil {
				t.Fatalf("setup create: %v", err)
			}
			sigBefore := collectCluster(t, raw)
			if names := taskNames(sigBefore); !reflect.DeepEqual(names, []string{"t-a", "t-b", "t-c"}) {
				t.Fatalf("setup state = %v", names)
			}

			// Inject the failure at the chosen phase.
			tc.inject(sc)

			failing := buildWDD(id, "new name", "new desc", newTasks)
			err := svc.Update(ctx, failing)
			if err == nil {
				t.Fatal("expected update to fail, got nil")
			}
			var aborted *gwsvc.UpdateNotAppliedError
			if !errors.As(err, &aborted) {
				t.Fatalf("expected *gwsvc.UpdateNotAppliedError, got %T: %v", err, err)
			}
			if !errors.Is(err, gwsvc.ErrUpdateNotApplied) {
				t.Fatalf("errors.Is(err, gwsvc.ErrUpdateNotApplied) = false for %v", err)
			}
			if len(aborted.RollbackErrs) != 0 {
				t.Fatalf("rollback reported errors: %v", aborted.RollbackErrs)
			}
			if !errors.Is(err, errInjectedFailure) {
				t.Fatalf("abort error does not wrap injected cause: %v", err)
			}

			// Cluster must be exactly the pre-update logical state.
			sigAfterFailure := collectCluster(t, raw)
			assertClusterState(t, sigBefore, sigAfterFailure)

			// And the caller's view (GET / Retrieve) must agree with it:
			// the failed update is not observable as the new description.
			observed := mustRetrieve(t, svc, id)
			if ids := wddTaskIDs(observed); !reflect.DeepEqual(ids, []string{"t-a", "t-b", "t-c"}) {
				t.Fatalf("caller observation after failed update = %v, want old task set", ids)
			}
			if observed.General.Name != "old name" {
				t.Fatalf("caller observed workflow name = %q, want old name", observed.General.Name)
			}

			// Remove the fault and retry the SAME WDD: it must succeed and
			// converge to the new description exactly once.
			sc.createHook, sc.updateHook, sc.deleteHook, sc.getHook, sc.listHook = nil, nil, nil, nil, nil
			retry := buildWDD(id, "new name", "new desc", newTasks)
			if err := svc.Update(ctx, retry); err != nil {
				t.Fatalf("retry with same WDD after rollback failed: %v", err)
			}
			sigAfterRetry := collectCluster(t, raw)
			if names := taskNames(sigAfterRetry); !reflect.DeepEqual(names, []string{"t-a", "t-c", "t-d"}) {
				t.Fatalf("retry task set = %v, want [t-a t-c t-d]", names)
			}
			wf := sigAfterRetry.Workflows[0]
			if wf.HumanName != "new name" || wf.HumanDescription != "new desc" {
				t.Fatalf("retry workflow spec = %+v", wf)
			}
			byName := map[string]taskState{}
			for _, tk := range sigAfterRetry.Tasks {
				byName[tk.Name] = tk
			}
			if byName["t-a"].Config["k"] != "new-a" {
				t.Errorf("t-a config after retry = %v", byName["t-a"].Config)
			}
			if byName["t-c"].Config["k"] != "new-c" {
				t.Errorf("t-c config after retry = %v", byName["t-c"].Config)
			}
			if _, ok := byName["t-b"]; ok {
				t.Errorf("obsolete task t-b survived the retry: %+v", byName["t-b"])
			}

			// A further identical retry must be stable (no accumulation).
			again := buildWDD(id, "new name", "new desc", newTasks)
			if err := svc.Update(ctx, again); err != nil {
				t.Fatalf("second retry: %v", err)
			}
			sigStable := collectCluster(t, raw)
			assertClusterState(t, sigAfterRetry, sigStable)
		})
	}
}

func TestUpdate_CommitConflict_RollsBackAndMapsAsConflict(t *testing.T) {
	svc, sc, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-commit-conflict"

	if err := svc.Create(ctx, buildWDD(id, "old", "", []wddTask{{id: "o1"}, {id: "o2"}})); err != nil {
		t.Fatalf("create: %v", err)
	}
	sigBefore := collectCluster(t, raw)

	// Simulate a stale resource version at the Workflow commit: the API
	// rejects the commit with a Conflict status error.
	sc.updateHook = func(_ context.Context, obj client.Object) error {
		if wf, ok := obj.(*enginev1.Workflow); ok && wf.Name == id {
			return apierrors.NewConflict(enginev1.Resource("workflows"), id, errors.New("object was modified"))
		}
		return nil
	}

	err := svc.Update(ctx, buildWDD(id, "new", "", []wddTask{{id: "n1"}}))
	if err == nil {
		t.Fatal("expected conflict error")
	}
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected apierrors.IsConflict(err) true (HTTP 409 mapping), got %T: %v", err, err)
	}
	var aborted *gwsvc.UpdateNotAppliedError
	if !errors.As(err, &aborted) {
		t.Fatalf("expected gwsvc.UpdateNotAppliedError wrapping conflict, got %T", err)
	}

	if got := collectCluster(t, raw); !reflect.DeepEqual(got, sigBefore) {
		t.Fatalf("state after commit conflict not restored\nwant: %#v\ngot:  %#v", sigBefore, got)
	}
	if ids := wddTaskIDs(mustRetrieve(t, svc, id)); !reflect.DeepEqual(ids, []string{"o1", "o2"}) {
		t.Fatalf("GET after conflict = %v, want old tasks", ids)
	}
}

// ---------------------------------------------------------------------------
// Tests: concurrency
// ---------------------------------------------------------------------------

func TestUpdate_ConcurrentSameWorkflow_WinnerCommitsLoserGetsConflict(t *testing.T) {
	svc, sc, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-concurrent"

	if err := svc.Create(ctx, buildWDD(id, "base", "", []wddTask{{id: "base-1"}})); err != nil {
		t.Fatalf("create base: %v", err)
	}

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var firstWfGet atomic.Int32

	// Hold request A inside its snapshot Get while it owns the per-workflow
	// lock, so request B deterministically observes the lock contention.
	sc.getHook = func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
		if _, isWF := obj.(*enginev1.Workflow); !isWF {
			return nil
		}
		if firstWfGet.Add(1) == 1 {
			close(enteredA)
			select {
			case <-releaseA:
			case <-time.After(30 * time.Second):
				return errors.New("test: timed out waiting for release")
			}
		}
		return nil
	}

	type result struct {
		err error
	}
	errA := make(chan error, 1)
	wddA := buildWDD(id, "description-A", "", []wddTask{
		{id: "a1", fn: "ClusterFunction/data-copy"},
		{id: "a2", fn: "ClusterFunction/data-copy"},
		{id: "a3", fn: "ClusterFunction/data-discard"},
	})
	go func() {
		errA <- svc.Update(ctx, wddA)
	}()

	select {
	case <-enteredA:
	case <-time.After(10 * time.Second):
		t.Fatal("request A never entered its critical section")
	}

	// B arrives while A is in flight: it must get an explicit conflict and
	// must not write anything.
	wddB := buildWDD(id, "description-B", "", []wddTask{{id: "b1"}, {id: "b2"}})
	errB := svc.Update(ctx, wddB)
	if errB == nil {
		t.Fatal("concurrent update B expected conflict, got success")
	}
	if !apierrors.IsConflict(errB) {
		t.Fatalf("B error = %T %v, want Conflict", errB, errB)
	}

	close(releaseA)
	select {
	case err := <-errA:
		if err != nil {
			t.Fatalf("winner A update failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("winner A did not finish")
	}

	// Final cluster state must be the complete description of exactly one
	// request: A. No B tasks, no base tasks, no mixed set.
	st := collectCluster(t, raw)
	if names := taskNames(st); !reflect.DeepEqual(names, []string{"a1", "a2", "a3"}) {
		t.Fatalf("final task set = %v, want A's [a1 a2 a3]", names)
	}
	if len(st.Workflows) != 1 || st.Workflows[0].HumanName != "description-A" {
		t.Fatalf("final workflow = %+v, want description-A", st.Workflows)
	}
	for _, tk := range st.Tasks {
		if tk.WorkflowRef != id || tk.Labels[enginev1.WorkflowNameLabel] != id {
			t.Errorf("task %s lost workflow affiliation: %+v", tk.Name, tk)
		}
	}
	if ids := wddTaskIDs(mustRetrieve(t, svc, id)); !reflect.DeepEqual(ids, []string{"a1", "a2", "a3"}) {
		t.Fatalf("final GET ids = %v, want A", ids)
	}
}

func TestUpdate_ConcurrentBurst_StateAlwaysMatchesOneCompleteDescription(t *testing.T) {
	svc, sc, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-burst"

	if err := svc.Create(ctx, buildWDD(id, "base", "", []wddTask{{id: "base-1"}})); err != nil {
		t.Fatalf("create base: %v", err)
	}

	// Widen the critical section slightly so contention is likely; the
	// invariant holds regardless of scheduling.
	sc.getHook = func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
		if _, isWF := obj.(*enginev1.Workflow); isWF {
			time.Sleep(2 * time.Millisecond)
		}
		return nil
	}

	const n = 16
	var wg sync.WaitGroup
	var success, conflicts, otherErrs atomic.Int32
	for g := 0; g < n; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			wdd := buildWDD(id, fmt.Sprintf("variant-%02d", g), "", []wddTask{
				{id: fmt.Sprintf("g%02d-a", g)},
				{id: fmt.Sprintf("g%02d-b", g)},
			})
			err := svc.Update(ctx, wdd)
			switch {
			case err == nil:
				success.Add(1)
			case apierrors.IsConflict(err):
				conflicts.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("goroutine %d got unexpected error: %v", g, err)
			}
		}()
	}
	wg.Wait()

	if success.Load() < 1 {
		t.Fatal("expected at least one successful update")
	}
	if otherErrs.Load() != 0 {
		t.Fatalf("unexpected non-conflict errors: %d", otherErrs.Load())
	}
	t.Logf("burst results: %d success, %d conflict", success.Load(), conflicts.Load())

	st := collectCluster(t, raw)
	names := taskNames(st)
	if len(st.Workflows) != 1 {
		t.Fatalf("expected 1 workflow, got %d", len(st.Workflows))
	}
	finalName := st.Workflows[0].HumanName

	// The final state must correspond wholesale to one submitted variant.
	matchedVariant := -1
	for g := 0; g < n; g++ {
		wantNames := []string{fmt.Sprintf("g%02d-a", g), fmt.Sprintf("g%02d-b", g)}
		if reflect.DeepEqual(names, wantNames) {
			if finalName != fmt.Sprintf("variant-%02d", g) {
				t.Fatalf("task set matches variant %d but workflow name is %q", g, finalName)
			}
			matchedVariant = g
			break
		}
	}
	if matchedVariant < 0 {
		t.Fatalf("final state %+v / tasks %v does not match any single submitted variant", st.Workflows[0], names)
	}
}

// ---------------------------------------------------------------------------
// Tests: delete / update interleaving
// ---------------------------------------------------------------------------

func TestUpdate_RejectsWorkflowAlreadyInDeletionFlow(t *testing.T) {
	ctx := context.Background()
	const id = "wf-deleting"

	// Seed a Workflow that already carries the protection finalizer and has
	// entered deletion (DeletionTimestamp set), plus its Tasks. This is the
	// state the workflow-manager leaves while cleanup is in progress.
	deletingWF := &enginev1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:              id,
			Finalizers:        []string{enginev1.WorkflowProtectionFinalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now().UTC()},
		},
		Spec: enginev1.WorkflowSpec{
			HumanReadable: &enginev1.HumanReadableWorkflowDescription{Name: ptr.To("deleting")},
		},
	}
	oldTask := &enginev1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "doomed-task",
			Labels: map[string]string{
				enginev1.WorkflowNamespaceLabel: testNamespace,
				enginev1.WorkflowNameLabel:      id,
			},
		},
		Spec: enginev1.TaskSpec{WorkflowRef: meta.LocalObjectReference{Name: id}},
	}
	svc, _, raw := newTestService(t, deletingWF, oldTask)

	sigBefore := collectCluster(t, raw)
	err := svc.Update(ctx, buildWDD(id, "resurrected", "", []wddTask{{id: "new-task"}}))
	if err == nil {
		t.Fatal("update of deleting workflow expected to fail")
	}
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected Conflict (409), got %T: %v", err, err)
	}

	sigAfter := collectCluster(t, raw)
	assertClusterState(t, sigBefore, sigAfter)
	wf := sigAfter.Workflows[0]
	if !wf.Deleting {
		t.Fatal("workflow must remain in deleting state after rejected update")
	}
	if names := taskNames(sigAfter); !reflect.DeepEqual(names, []string{"doomed-task"}) {
		t.Fatalf("tasks changed after rejected update: %v", names)
	}
}

func TestDelete_ThenUpdate_ReturnsNotFoundAndDoesNotResurrect(t *testing.T) {
	svc, _, raw := newTestService(t)
	ctx := context.Background()
	const id = "wf-deleted"

	if err := svc.Create(ctx, buildWDD(id, "alive", "", []wddTask{{id: "t1"}})); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.Delete(ctx, &nbmpv2.Workflow{General: nbmpv2.General{ID: id}}); err != nil {
		t.Fatalf("delete: %v", err)
	}

	err := svc.Update(ctx, buildWDD(id, "back", "", []wddTask{{id: "t2"}}))
	if !apierrors.IsNotFound(err) {
		t.Fatalf("update after delete expected NotFound, got %T: %v", err, err)
	}

	st := collectCluster(t, raw)
	if len(st.Workflows) != 0 {
		t.Fatalf("workflow was resurrected by the failed update: %+v", st.Workflows)
	}
	// Note: the gateway Delete removes only the Workflow object; in a real
	// cluster the Tasks are reaped through owner-reference garbage
	// collection and the workflow/task controllers. The fake client runs no
	// controllers or GC, so the labeled Task record may remain here; it is
	// unreachable through the Workflow API because the Workflow is gone and
	// every Update/Retrieve for the id now fails with NotFound.
}

func TestDelete_OnFinalizerWorkflowEntersDeletionAndUpdateRejected(t *testing.T) {
	ctx := context.Background()
	const id = "wf-finalizer-delete"

	// A Workflow with the protection finalizer: the Kubernetes API (and the
	// fake client's delete semantics) sets DeletionTimestamp instead of
	// removing the object immediately.
	wf := &enginev1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:       id,
			Finalizers: []string{enginev1.WorkflowProtectionFinalizer},
		},
	}
	svc, _, raw := newTestService(t, wf)

	if err := svc.Delete(ctx, &nbmpv2.Workflow{General: nbmpv2.General{ID: id}}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got := &enginev1.Workflow{}
	if err := raw.Get(ctx, client.ObjectKey{Name: id}, got); err != nil {
		t.Fatalf("get workflow after delete: %v", err)
	}
	if got.DeletionTimestamp.IsZero() {
		t.Fatal("expected DeletionTimestamp to be set while finalizer remains")
	}

	err := svc.Update(ctx, buildWDD(id, "should-not-revive", "", []wddTask{{id: "x"}}))
	if !apierrors.IsConflict(err) {
		t.Fatalf("update during deletion expected Conflict, got %T: %v", err, err)
	}
	got2 := &enginev1.Workflow{}
	if err := raw.Get(ctx, client.ObjectKey{Name: id}, got2); err != nil {
		t.Fatalf("get workflow after rejected update: %v", err)
	}
	if got2.DeletionTimestamp.IsZero() {
		t.Fatal("DeletionTimestamp was cleared by the update (workflow revived)")
	}
	if got2.Spec.HumanReadable != nil && got2.Spec.HumanReadable.Name != nil && *got2.Spec.HumanReadable.Name == "should-not-revive" {
		t.Fatal("deleting workflow spec was modified by rejected update")
	}
}
