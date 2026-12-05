package reconciler

import (
	"context"
	"fmt"
	"testing"

	argowfv1 "github.com/argoproj/argo-workflows/v3/pkg/apis/workflow/v1alpha1"
	"github.com/pzhenzhou/lakeflow-controller/api/v1alpha1"
	"github.com/pzhenzhou/lakeflow-controller/pkg/adapter"
	"github.com/pzhenzhou/lakeflow-controller/pkg/cloudprofile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeArgoCluster is a minimal in-memory cluster for Argo resources. It lets tests
// exercise the create-or-update convergence path without a real API server: Get/List
// observe the stored objects and Create/Update/Delete mutate them.
type fakeArgoCluster struct {
	workflowTemplates map[string]*argowfv1.WorkflowTemplate
	workflows         map[string]*argowfv1.Workflow
	cronWorkflows     map[string]*argowfv1.CronWorkflow

	createErr func(obj client.Object) error
	updateErr func(obj client.Object) error
	deleteErr func(obj client.Object) error

	createCalls int
	updateCalls int
	deleteCalls int
}

func newFakeArgoCluster() *fakeArgoCluster {
	return &fakeArgoCluster{
		workflowTemplates: make(map[string]*argowfv1.WorkflowTemplate),
		workflows:         make(map[string]*argowfv1.Workflow),
		cronWorkflows:     make(map[string]*argowfv1.CronWorkflow),
	}
}

func (f *fakeArgoCluster) Create(_ context.Context, obj client.Object) error {
	if f.createErr != nil {
		if err := f.createErr(obj); err != nil {
			return err
		}
	}
	f.createCalls++
	switch o := obj.(type) {
	case *argowfv1.WorkflowTemplate:
		if _, ok := f.workflowTemplates[o.Name]; ok {
			return errors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflowtemplates"}, o.Name)
		}
		// The API server assigns a UID on create; the reconciler's template-readiness
		// check waits for it, so simulate it here.
		o.UID = "uid-" + o.Name
		f.workflowTemplates[o.Name] = o.DeepCopy()
	case *argowfv1.CronWorkflow:
		if _, ok := f.cronWorkflows[o.Name]; ok {
			return errors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "cronworkflows"}, o.Name)
		}
		o.UID = "uid-" + o.Name
		f.cronWorkflows[o.Name] = o.DeepCopy()
	case *argowfv1.Workflow:
		if _, ok := f.workflows[o.Name]; ok {
			return errors.NewAlreadyExists(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, o.Name)
		}
		o.UID = "uid-" + o.Name
		f.workflows[o.Name] = o.DeepCopy()
	}
	return nil
}

func (f *fakeArgoCluster) Get(_ context.Context, name, _ string, obj client.Object) error {
	switch o := obj.(type) {
	case *argowfv1.WorkflowTemplate:
		if wt, ok := f.workflowTemplates[name]; ok {
			wt.DeepCopyInto(o)
			return nil
		}
		return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflowtemplates"}, name)
	case *argowfv1.CronWorkflow:
		if cw, ok := f.cronWorkflows[name]; ok {
			cw.DeepCopyInto(o)
			return nil
		}
		return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "cronworkflows"}, name)
	case *argowfv1.Workflow:
		if wf, ok := f.workflows[name]; ok {
			wf.DeepCopyInto(o)
			return nil
		}
		return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, name)
	}
	return fmt.Errorf("unsupported type %T", obj)
}

func (f *fakeArgoCluster) List(_ context.Context, _ string, obj client.ObjectList, _ ...client.ListOption) error {
	switch o := obj.(type) {
	case *argowfv1.WorkflowTemplateList:
		o.Items = nil
		for _, wt := range f.workflowTemplates {
			o.Items = append(o.Items, *wt.DeepCopy())
		}
	case *argowfv1.CronWorkflowList:
		o.Items = nil
		for _, cw := range f.cronWorkflows {
			o.Items = append(o.Items, *cw.DeepCopy())
		}
	case *argowfv1.WorkflowList:
		o.Items = nil
		for _, wf := range f.workflows {
			o.Items = append(o.Items, *wf.DeepCopy())
		}
	default:
		return fmt.Errorf("unsupported list type %T", obj)
	}
	return nil
}

func (f *fakeArgoCluster) Update(_ context.Context, obj client.Object) error {
	if f.updateErr != nil {
		if err := f.updateErr(obj); err != nil {
			return err
		}
	}
	f.updateCalls++
	switch o := obj.(type) {
	case *argowfv1.WorkflowTemplate:
		f.workflowTemplates[o.Name] = o.DeepCopy()
	case *argowfv1.CronWorkflow:
		f.cronWorkflows[o.Name] = o.DeepCopy()
	case *argowfv1.Workflow:
		f.workflows[o.Name] = o.DeepCopy()
	}
	return nil
}

func (f *fakeArgoCluster) Delete(_ context.Context, name, _ string, obj client.Object) error {
	if f.deleteErr != nil {
		if err := f.deleteErr(obj); err != nil {
			return err
		}
	}
	f.deleteCalls++
	switch obj.(type) {
	case *argowfv1.WorkflowTemplate:
		if _, ok := f.workflowTemplates[name]; !ok {
			return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflowtemplates"}, name)
		}
		delete(f.workflowTemplates, name)
	case *argowfv1.CronWorkflow:
		if _, ok := f.cronWorkflows[name]; !ok {
			return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "cronworkflows"}, name)
		}
		delete(f.cronWorkflows, name)
	case *argowfv1.Workflow:
		if _, ok := f.workflows[name]; !ok {
			return errors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "workflows"}, name)
		}
		delete(f.workflows, name)
	}
	return nil
}

func (f *fakeArgoCluster) CreateOrUpdate(ctx context.Context, obj client.Object) error {
	return f.Create(ctx, obj)
}

func (f *fakeArgoCluster) Patch(context.Context, string, string, client.Object, []byte, types.PatchType) error {
	return nil
}

var _ interface {
	Create(context.Context, client.Object) error
	Get(context.Context, string, string, client.Object) error
	List(context.Context, string, client.ObjectList, ...client.ListOption) error
	Update(context.Context, client.Object) error
	Delete(context.Context, string, string, client.Object) error
	CreateOrUpdate(context.Context, client.Object) error
	Patch(context.Context, string, string, client.Object, []byte, types.PatchType) error
} = (*fakeArgoCluster)(nil)

// newConvergenceReconciler builds a reconcilerImpl backed by the fake cluster and a
// real converter. k8Client is a controller-runtime fake client holding the LakeFlow.
func newConvergenceReconciler(t *testing.T, cluster *fakeArgoCluster, k8 client.Client) *reconcilerImpl {
	t.Helper()
	profile, err := cloudprofile.Builtin(cloudprofile.ProviderAliyun)
	require.NoError(t, err)
	converter := adapter.NewWorkflowConverter(profile)
	return &reconcilerImpl{
		resourceManager:   cluster,
		workflowConverter: converter,
		k8Client:          k8,
		processor:         newResourceProcessor(cluster, newResourceValidator(cluster), newResourceComparator()),
	}
}

func scheduleLakeFlow(name, ns, cron string) *v1alpha1.LakeFlow {
	lw := &v1alpha1.LakeFlow{}
	lw.Name = name
	lw.Namespace = ns
	lw.Spec.WorkflowTrigger.Schedule.Cron = cron
	lw.Spec.Tasks = []v1alpha1.Task{{
		Name:     "task-a",
		Executor: v1alpha1.TaskExecutorBash,
		TaskSpec: v1alpha1.TaskSpec{
			CommandExecutorSpec: bashCommandSpec(),
		},
	}}
	return lw
}

func bashCommandSpec() *v1alpha1.CommandExecutorSpec {
	return &v1alpha1.CommandExecutorSpec{
		Image:      "busybox:1.36",
		InlineMode: &v1alpha1.InlineMode{Command: []string{"echo", "hi"}},
	}
}

func dependencyLakeFlow(name, ns string) *v1alpha1.LakeFlow {
	lw := scheduleLakeFlow(name, ns, "")
	lw.Spec.WorkflowTrigger.Schedule.Cron = ""
	lw.Spec.WorkflowTrigger.Depend.Workflows = []v1alpha1.Upstream{{Name: "up", Namespace: ns}}
	return lw
}

// TestPruneDeletesStaleCronWorkflowWhenLeavingSchedule verifies that a CronWorkflow
// left in the cluster after the spec moved to dependency is deleted even though the
// status pointer no longer names it (lost status), and no duplicate is left behind.
func TestPruneDeletesStaleCronWorkflowWhenLeavingSchedule(t *testing.T) {
	cluster := newFakeArgoCluster()
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.WorkflowNameLabel: "example",
				v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
			},
		},
	}
	r := newConvergenceReconciler(t, cluster, nil)

	desired := dependencyLakeFlow("example", "default")
	require.NoError(t, r.pruneManagedCronWorkflows(context.Background(), desired))

	assert.NotContains(t, cluster.cronWorkflows, "example", "stale CronWorkflow must be deleted")
}

// TestPruneKeepsCanonicalCronWorkflowInScheduleMode verifies that in schedule mode the
// canonical CronWorkflow (named after the LakeFlow) is kept while a duplicate with a
// different name is removed.
func TestPruneKeepsCanonicalCronWorkflowInScheduleMode(t *testing.T) {
	cluster := newFakeArgoCluster()
	labels := map[string]string{
		v1alpha1.WorkflowNameLabel: "example",
		v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
	}
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", Labels: labels},
	}
	cluster.cronWorkflows["example-dup"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "example-dup", Namespace: "default", Labels: labels},
	}
	r := newConvergenceReconciler(t, cluster, nil)

	desired := scheduleLakeFlow("example", "default", "*/5 * * * *")
	require.NoError(t, r.pruneManagedCronWorkflows(context.Background(), desired))

	assert.Contains(t, cluster.cronWorkflows, "example", "canonical CronWorkflow must be kept")
	assert.NotContains(t, cluster.cronWorkflows, "example-dup", "duplicate CronWorkflow must be deleted")
}

// TestApplyDesiredResourcesPinsCronWorkflowToTemplateVersion verifies the core version
// invariant on apply: status template, the CronWorkflow's template ref, and the created
// template all resolve to the same version name.
func TestApplyDesiredResourcesPinsCronWorkflowToTemplateVersion(t *testing.T) {
	cluster := newFakeArgoCluster()
	r := newConvergenceReconciler(t, cluster, nil)

	lw := scheduleLakeFlow("example", "default", "*/5 * * * *")
	existing := &v1alpha1.LakeFlow{}
	existing.Name = lw.Name
	existing.Namespace = lw.Namespace
	existing.Status.WorkflowTemplate = "" // first apply, no prior status

	result, err := r.applyDesiredResources(context.Background(), lw, existing)
	require.NoError(t, err)

	templateName := result.ResourceNames["WorkflowTemplate"]
	cronName := result.ResourceNames["CronWorkflow"]
	require.NotEmpty(t, templateName)
	require.NotEmpty(t, cronName)

	wt, ok := cluster.workflowTemplates[templateName]
	require.True(t, ok, "template %q must exist", templateName)
	cw, ok := cluster.cronWorkflows[cronName]
	require.True(t, ok, "cronworkflow %q must exist", cronName)
	require.NotNil(t, cw.Spec.WorkflowSpec.WorkflowTemplateRef)

	assert.Equal(t, templateName, cw.Spec.WorkflowSpec.WorkflowTemplateRef.Name,
		"CronWorkflow must reference the applied template version")
	assert.NotEmpty(t, wt.GetLabels()[v1alpha1.WorkflowTemplateContentHashLabel])
}

// TestApplyDesiredResourcesReusesVersionOnReentrantApply verifies that re-applying the
// same spec (e.g. a retried reconcile after a partial failure) reuses the existing
// template version instead of allocating a new one, so status/cron/rerun stay pinned.
func TestApplyDesiredResourcesReusesVersionOnReentrantApply(t *testing.T) {
	cluster := newFakeArgoCluster()
	r := newConvergenceReconciler(t, cluster, nil)

	lw := scheduleLakeFlow("example", "default", "*/5 * * * *")

	first := &v1alpha1.LakeFlow{}
	first.Name, first.Namespace = lw.Name, lw.Namespace
	res1, err := r.applyDesiredResources(context.Background(), lw, first)
	require.NoError(t, err)
	templateName := res1.ResourceNames["WorkflowTemplate"]

	// Simulate status catch-up to the created template, then re-apply identical spec.
	second := &v1alpha1.LakeFlow{}
	second.Name, second.Namespace = lw.Name, lw.Namespace
	second.Status.WorkflowTemplate = templateName
	second.Status.CronWorkflow = res1.ResourceNames["CronWorkflow"]

	res2, err := r.applyDesiredResources(context.Background(), lw, second)
	require.NoError(t, err)

	assert.Equal(t, templateName, res2.ResourceNames["WorkflowTemplate"],
		"identical spec must reuse the existing template version")
	assert.Len(t, cluster.workflowTemplates, 1, "no new template version should be allocated")
}

// TestApplyDesiredResourcesAllocatesNewVersionOnTopologyChange verifies that a genuine
// topology change creates a new versioned template and repoints the CronWorkflow, leaving
// the old template in place (retention policy owns deletion).
func TestApplyDesiredResourcesAllocatesNewVersionOnTopologyChange(t *testing.T) {
	cluster := newFakeArgoCluster()
	r := newConvergenceReconciler(t, cluster, nil)

	lw := scheduleLakeFlow("example", "default", "*/5 * * * *")
	first := &v1alpha1.LakeFlow{}
	first.Name, first.Namespace = lw.Name, lw.Namespace
	res1, err := r.applyDesiredResources(context.Background(), lw, first)
	require.NoError(t, err)
	oldTemplate := res1.ResourceNames["WorkflowTemplate"]

	// Change topology: add a second task.
	lw.Spec.Tasks = append(lw.Spec.Tasks, v1alpha1.Task{
		Name:     "task-b",
		Executor: v1alpha1.TaskExecutorBash,
		TaskSpec: v1alpha1.TaskSpec{CommandExecutorSpec: bashCommandSpec()},
	})
	second := &v1alpha1.LakeFlow{}
	second.Name, second.Namespace = lw.Name, lw.Namespace
	second.Status.WorkflowTemplate = oldTemplate
	second.Status.CronWorkflow = res1.ResourceNames["CronWorkflow"]

	res2, err := r.applyDesiredResources(context.Background(), lw, second)
	require.NoError(t, err)

	newTemplate := res2.ResourceNames["WorkflowTemplate"]
	assert.NotEqual(t, oldTemplate, newTemplate, "topology change must allocate a new version")

	cw := cluster.cronWorkflows[res2.ResourceNames["CronWorkflow"]]
	require.NotNil(t, cw)
	assert.Equal(t, newTemplate, cw.Spec.WorkflowSpec.WorkflowTemplateRef.Name,
		"CronWorkflow must be repointed at the new version")

	assert.Contains(t, cluster.workflowTemplates, oldTemplate,
		"old template must be preserved (deleted only by retention GC)")
}

// TestApplyDesiredResourcesCleanupFailureAbortsStatus verifies that when cleanup of the
// obsolete CronWorkflow fails, the apply returns an error and does NOT create the new
// desired resources / advance to a state that assumes the old schedule is gone.
func TestApplyDesiredResourcesCleanupFailureAbortsStatus(t *testing.T) {
	cluster := newFakeArgoCluster()
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.WorkflowNameLabel: "example",
				v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
			},
		},
	}
	cluster.deleteErr = func(client.Object) error {
		return fmt.Errorf("transient delete failure")
	}
	r := newConvergenceReconciler(t, cluster, nil)

	desired := dependencyLakeFlow("example", "default")
	existing := &v1alpha1.LakeFlow{}
	existing.Name, existing.Namespace = desired.Name, desired.Namespace
	existing.Status.CronWorkflow = "example"

	_, err := r.applyDesiredResources(context.Background(), desired, existing)
	require.Error(t, err, "cleanup failure must abort the apply")

	// The stale CronWorkflow is still present; re-entry will retry the same delete.
	assert.Contains(t, cluster.cronWorkflows, "example")
}

// TestWorkflowTemplateGCProtectsReferencedTemplate verifies the retention GC never deletes
// a WorkflowTemplate that a live CronWorkflow still references, even when it is older than
// the retention window and would otherwise be pruned.
func TestWorkflowTemplateGCProtectsReferencedTemplate(t *testing.T) {
	cluster := newFakeArgoCluster()
	labels := map[string]string{
		v1alpha1.WorkflowNameLabel: "example",
		v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
	}
	// Six managed versions; the oldest is referenced by the live CronWorkflow.
	for _, ts := range []int64{1700000000, 1700000010, 1700000020, 1700000030, 1700000040, 1700000050} {
		name := fmt.Sprintf("example-template-%d", ts)
		cluster.workflowTemplates[name] = &argowfv1.WorkflowTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: labels},
		}
	}
	referenced := "example-template-1700000000"
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", Labels: labels},
		Spec: argowfv1.CronWorkflowSpec{
			WorkflowSpec: argowfv1.WorkflowSpec{
				WorkflowTemplateRef: &argowfv1.WorkflowTemplateRef{Name: referenced},
			},
		},
	}
	r := newConvergenceReconciler(t, cluster, nil)

	// keepName is the newest version. GC prunes unprotected versions beyond the
	// retention count, but must never remove the referenced (oldest) one.
	r.processor.workflowTemplateGC(context.Background(), scheduleLakeFlow("example", "default", "*/5 * * * *"), "example-template-1700000050")

	assert.Contains(t, cluster.workflowTemplates, referenced,
		"referenced template must not be garbage-collected")
	assert.Less(t, len(cluster.workflowTemplates), 6,
		"GC should still prune unprotected old versions")
	assert.GreaterOrEqual(t, len(cluster.workflowTemplates), 4,
		"GC must retain the referenced and newest templates")
}

func newFakeK8sClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// TestProcessDeletesStaleCronWorkflowWithLostStatus exercises the full reconcile decision
// flow: the LakeFlow's status pointer no longer names the CronWorkflow (lost status),
// but the old CronWorkflow still exists in the cluster and keeps firing. Process must
// delete it and converge to dependency mode — proving the "status advanced but
// old scheduler still running" intermediate state resolves on re-entry.
func TestProcessDeletesStaleCronWorkflowWithLostStatus(t *testing.T) {
	cluster := newFakeArgoCluster()
	labels := map[string]string{
		v1alpha1.WorkflowNameLabel: "example",
		v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
	}
	// Old, still-live CronWorkflow (stale scheduler).
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", Labels: labels},
	}
	// An existing managed template so the "templateExists" precondition is satisfied.
	cluster.workflowTemplates["example-template-1700000000"] = &argowfv1.WorkflowTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "example-template-1700000000", Namespace: "default", Labels: labels},
	}
	// LakeFlow in the cluster with a status that no longer points at the cron/template.
	existing := dependencyLakeFlow("example", "default")
	existing.Generation = 2
	existing.Status.ObservedGeneration = 2 // already reconciled for this generation
	existing.Status.WorkflowTemplate = ""  // lost status pointer
	existing.Status.CronWorkflow = ""      // lost status pointer

	k8 := newFakeK8sClient(t, existing.DeepCopy())
	r := newConvergenceReconciler(t, cluster, k8)

	result, err := r.Process(context.Background(), existing.DeepCopy())
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.NotContains(t, cluster.cronWorkflows, "example",
		"stale CronWorkflow must be removed on convergence even with lost status")
}

// TestEnsureConvergedRebuildsMissingCronWorkflow verifies that when schedule mode is
// desired but the CronWorkflow is absent, the audit requests a full apply (needApply).
func TestEnsureConvergedRebuildsMissingCronWorkflow(t *testing.T) {
	cluster := newFakeArgoCluster()
	r := newConvergenceReconciler(t, cluster, nil)

	lw := scheduleLakeFlow("example", "default", "*/5 * * * *")
	existing := &v1alpha1.LakeFlow{}
	existing.Name, existing.Namespace = lw.Name, lw.Namespace
	existing.Status.WorkflowTemplate = "" // no template version recorded → no content probe compare

	_, needApply, err := r.ensureConverged(context.Background(), lw, existing)
	require.NoError(t, err)
	assert.True(t, needApply, "a missing CronWorkflow must trigger a full apply")
}

// TestEnsureConvergedRepairsStaleCronWorkflowReference verifies that when the CronWorkflow
// references a different template version than status, the audit requests a full apply.
func TestEnsureConvergedRepairsStaleCronWorkflowReference(t *testing.T) {
	cluster := newFakeArgoCluster()
	labels := map[string]string{
		v1alpha1.WorkflowNameLabel: "example",
		v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
	}
	cluster.cronWorkflows["example"] = &argowfv1.CronWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default", Labels: labels},
		Spec: argowfv1.CronWorkflowSpec{
			WorkflowSpec: argowfv1.WorkflowSpec{
				WorkflowTemplateRef: &argowfv1.WorkflowTemplateRef{Name: "example-template-1700000020"},
			},
		},
	}
	r := newConvergenceReconciler(t, cluster, nil)

	lw := scheduleLakeFlow("example", "default", "*/5 * * * *")
	existing := &v1alpha1.LakeFlow{}
	existing.Name, existing.Namespace = lw.Name, lw.Namespace
	existing.Status.WorkflowTemplate = "example-template-1700000010" // status says a different version

	_, needApply, err := r.ensureConverged(context.Background(), lw, existing)
	require.NoError(t, err)
	assert.True(t, needApply, "a stale CronWorkflow template reference must trigger a repair apply")
}
