package reconciler

import (
	"context"
	"fmt"
	"sort"
	"time"

	"k8s.io/client-go/rest"

	argowfv1 "github.com/argoproj/argo-workflows/v3/pkg/apis/workflow/v1alpha1"
	"github.com/pzhenzhou/lakeflow-controller/api/v1alpha1"
	"github.com/pzhenzhou/lakeflow-controller/pkg/adapter"
	"github.com/pzhenzhou/lakeflow-controller/pkg/adapter/argoclient"
	"github.com/pzhenzhou/lakeflow-controller/pkg/cloud"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LakeFlowResourceProcessor handles the core reconciliation logic for LakeFlow resources
// It is responsible for creating and updating Argo resources based on the declared state
type LakeFlowResourceProcessor interface {
	// Process creates or updates Argo resources based on the LakeFlow specification
	// It returns the action taken and any error that occurred
	Process(ctx context.Context, lw *v1alpha1.LakeFlow) (*ReconcileResult, error)
}

// reconcilerImpl implements the LakeFlowResourceProcessor interface
type reconcilerImpl struct {
	resourceManager   argoclient.ArgoResourceClient
	workflowConverter adapter.WorkflowConverter
	provider          cloud.Provider
	k8Client          client.Client
	// config is the cluster connection used by the converter; it is a
	// construction-time dependency, not per-reconcile state.
	config *rest.Config

	// processor owns the validator/comparator delegates; reconcilerImpl drives
	// all resource CRUD through it rather than holding those delegates directly.
	processor *resourceProcessor
}

type workflowTriggerClass string

const (
	triggerClassSchedule   workflowTriggerClass = "schedule"
	triggerClassDependency workflowTriggerClass = "dependency"
	triggerClassImmediate  workflowTriggerClass = "immediate"
)

// NewLakeFlowReconciler creates a new LakeFlowResourceProcessor
func NewLakeFlowReconciler(
	resourceManager argoclient.ArgoResourceClient,
	workflowConverter adapter.WorkflowConverter,
	provider cloud.Provider,
	k8Client client.Client,
	config *rest.Config,
) LakeFlowResourceProcessor {
	// Initialize delegate components
	comparator := newResourceComparator()
	validator := newResourceValidator(resourceManager)
	processor := newResourceProcessor(resourceManager, validator, comparator)

	return &reconcilerImpl{
		resourceManager:   resourceManager,
		workflowConverter: workflowConverter,
		provider:          provider,
		k8Client:          k8Client,
		config:            config,
		processor:         processor,
	}
}

// Process converges the LakeFlow's Argo resources to the desired state declared by
// its spec. It is designed to be re-entrant and convergent: any partial failure
// (cleanup or creation) leaves the controller able to make progress on the next
// reconcile, and repeated reconciles of an unchanged spec do not churn resources.
//
// Decision flow:
//  1. Fetch the existing LakeFlow (status is still the last observed state, even if
//     its WorkflowTemplate was deleted).
//  2. If a spec change is outstanding (generation > observedGeneration) or the
//     template is missing, run the full desired-state apply: clean obsolete trigger
//     resources, allocate/reuse a template version, then create-or-update resources.
//  3. Otherwise run a convergence audit that fixes drift which does not bump
//     generation: a stale CronWorkflow left from a trigger migration, duplicate
//     CronWorkflows, or a CronWorkflow pointing at the wrong template version.
//     If the audit finds the schedule resource missing, it falls through to apply.
//
// Note: Dependency triggering is handled by Lake Watcher (external service).
// Lakeflow Controller only manages WorkflowTemplate, CronWorkflow, and Workflow resources.
func (r *reconcilerImpl) Process(ctx context.Context, lw *v1alpha1.LakeFlow) (*ReconcileResult, error) {
	logger.Info("Starting reconciliation", "lakeflow", lw.Name, "namespace", lw.Namespace)

	existingLW, err := r.getExistingLakeFlow(ctx, lw)
	if err != nil {
		return errorResult(err, "Failed to get LakeFlow: %v", err), err
	}
	if existingLW == nil {
		// Not observable yet (should not normally happen inside Reconcile, which already
		// fetched it). Treat as a fresh object with empty status so the apply path runs.
		existingLW = &v1alpha1.LakeFlow{}
	}

	templateExists, err := r.workflowTemplateExists(ctx, existingLW)
	if err != nil {
		return errorResult(err, "Failed to check WorkflowTemplate: %v", err), err
	}

	hasChanges, err := r.hasLakeFlowChanged(lw, existingLW)
	if err != nil {
		return errorResult(err, "Failed to detect changes: %v", err), err
	}
	if templateExists && !hasChanges {
		hasChanges, err = r.hasSparkPVCLabelDrift(ctx, lw, existingLW)
		if err != nil {
			return errorResult(err, "Failed to check Spark PVC label drift: %v", err), err
		}
	}

	// A missing template means the previously reconciled resources were lost
	// (manual deletion or an interrupted apply); reconstruct them regardless of
	// generation so the LakeFlow converges back to a usable state.
	if !templateExists {
		logger.Info("WorkflowTemplate missing or not yet created, applying desired resources",
			"lakeflow", lw.Name,
			"statusTemplate", existingLW.Status.WorkflowTemplate)
		return r.applyDesiredResources(ctx, lw, existingLW)
	}

	if !hasChanges {
		result, needApply, auditErr := r.ensureConverged(ctx, lw, existingLW)
		if auditErr != nil {
			return errorResult(auditErr, "Failed to converge resources: %v", auditErr), auditErr
		}
		if !needApply {
			logger.Info("No changes detected in LakeFlow spec", "lakeflow", lw.Name)
			return result, nil
		}
		logger.Info("Convergence audit requires resource repair", "lakeflow", lw.Name,
			"reason", result.Message)
		return r.applyDesiredResources(ctx, lw, existingLW)
	}

	logger.Info("Changes detected in LakeFlow, updating resources", "lakeflow", lw.Name)
	return r.applyDesiredResources(ctx, lw, existingLW)
}

// getExistingLakeFlow fetches the LakeFlow object from the cluster. It returns
// (nil, nil) when the object is not found so callers can treat it as a fresh
// object, and returns the object (populated status) otherwise.
func (r *reconcilerImpl) getExistingLakeFlow(ctx context.Context, lw *v1alpha1.LakeFlow) (*v1alpha1.LakeFlow, error) {
	existingLW := &v1alpha1.LakeFlow{}
	err := r.k8Client.Get(ctx, client.ObjectKey{Name: lw.Name, Namespace: lw.Namespace}, existingLW)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("LakeFlow not found in cluster, treating as fresh", "lakeflow", lw.Name)
			return nil, nil
		}
		logger.Error(err, "Failed to get LakeFlow from cluster", "name", lw.Name, "namespace", lw.Namespace)
		return nil, fmt.Errorf("failed to get LakeFlow: %w", err)
	}
	return existingLW, nil
}

// workflowTemplateExists reports whether the WorkflowTemplate recorded in status
// actually exists in the cluster. A status template that is empty or not found
// yields false (the LakeFlow needs (re)provisioning).
func (r *reconcilerImpl) workflowTemplateExists(ctx context.Context, existingLW *v1alpha1.LakeFlow) (bool, error) {
	if existingLW.Status.WorkflowTemplate == "" {
		return false, nil
	}
	workflowTemplateName := existingLW.Status.WorkflowTemplate
	workflowTemplate := &argowfv1.WorkflowTemplate{}
	err := r.resourceManager.Get(ctx, workflowTemplateName, existingLW.Namespace, workflowTemplate)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("WorkflowTemplate tracked in status but not found in cluster, will recreate",
				"template", workflowTemplateName,
				"lakeflow", existingLW.Name,
				"warning", "Template may have been manually deleted")
			return false, nil
		}
		logger.Error(err, "Failed to get WorkflowTemplate", "name", workflowTemplateName, "namespace", existingLW.Namespace)
		return false, fmt.Errorf("failed to get WorkflowTemplate: %w", err)
	}
	return true, nil
}

// hasLakeFlowChanged determines if the LakeFlow has changes that need reconciliation.
// It uses the standard Kubernetes pattern: comparing metadata.generation with status.observedGeneration.
// When generation > observedGeneration, it means the spec has been updated but not yet reconciled.
func (r *reconcilerImpl) hasLakeFlowChanged(desired *v1alpha1.LakeFlow, existing *v1alpha1.LakeFlow) (bool, error) {
	currentGeneration := desired.Generation
	observedGeneration := existing.Status.ObservedGeneration

	logger.Info("Comparing LakeFlow generations for changes",
		"lakeflow", desired.Name,
		"currentGeneration", currentGeneration,
		"observedGeneration", observedGeneration)

	// If generation hasn't been observed yet (initial creation or old resource without observedGeneration),
	// or if generation has increased, we need to reconcile
	if currentGeneration > observedGeneration {
		logger.Info("LakeFlow has unreconciled changes",
			"lakeflow", desired.Name,
			"generationDiff", currentGeneration-observedGeneration)
		return true, nil
	}

	// No generation change. The final "no changes" decision is logged by Process
	// once the Spark PVC label-drift check (which runs next) has also been ruled out.
	return false, nil
}

// hasSparkPVCLabelDrift checks whether the tracked Spark PVC labels on the
// LakeFlow differ from those stamped on the current WorkflowTemplate.
// This catches label-only updates that do not increment metadata.generation.
func (r *reconcilerImpl) hasSparkPVCLabelDrift(ctx context.Context, desired *v1alpha1.LakeFlow, existing *v1alpha1.LakeFlow) (bool, error) {
	templateName := existing.Status.WorkflowTemplate
	if templateName == "" {
		return false, nil
	}

	wt := &argowfv1.WorkflowTemplate{}
	if err := r.resourceManager.Get(ctx, templateName, existing.Namespace, wt); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("failed to get WorkflowTemplate for label drift check: %w", err)
	}

	if adapter.SparkPVCLabelsChanged(desired.GetLabels(), wt.GetLabels()) {
		logger.Info("Spark PVC label drift detected",
			"lakeflow", desired.Name,
			"template", templateName,
			"desiredLabels", adapter.ExtractTrackedSparkPVCLabels(desired.GetLabels()),
			"templateLabels", adapter.ExtractTrackedSparkPVCLabels(wt.GetLabels()))
		return true, nil
	}
	return false, nil
}

// applyInfra ensures the desired storage objects (object-storage StorageClass/PVC
// and executor local-dir StorageClass) exist before the Argo resources that
// reference them are created. PR4 moved these side effects out of the adapter
// builders; the builders now only describe the objects.
//
// Semantics are a faithful relocation of the previous create-if-not-exists
// behavior:
//   - StorageClass is shared cluster-scoped infra: get-or-create only, never
//     mutated and never owner-referenced from a namespaced LakeFlow.
//   - The OSS PVC is shared across workflows in a namespace, so it is created
//     without an owner reference (owning it would garbage-collect a PVC other
//     workflows still use).
func (r *reconcilerImpl) applyInfra(ctx context.Context, lw *v1alpha1.LakeFlow) error {
	provider := r.provider
	if provider == nil {
		provider = cloud.NewAliyunProvider()
	}
	localDir, err := adapter.SparkLocalDirRequest(lw)
	if err != nil {
		return fmt.Errorf("failed to parse Spark local-dir storage request: %w", err)
	}
	infra, err := provider.DescribeWorkflowStorage(lw, localDir)
	if err != nil {
		return fmt.Errorf("failed to describe workflow storage: %w", err)
	}

	for _, sc := range infra.StorageClasses {
		existing := &storagev1.StorageClass{}
		getErr := r.k8Client.Get(ctx, client.ObjectKey{Name: sc.Name}, existing)
		if getErr == nil {
			continue
		}
		if !errors.IsNotFound(getErr) {
			return fmt.Errorf("failed to get StorageClass %s: %w", sc.Name, getErr)
		}
		if createErr := r.k8Client.Create(ctx, sc); createErr != nil && !errors.IsAlreadyExists(createErr) {
			return fmt.Errorf("failed to create StorageClass %s: %w", sc.Name, createErr)
		}
		logger.Info("Created StorageClass for LakeFlow", "storageClass", sc.Name, "lakeflow", lw.Name)
	}

	for _, pvc := range infra.PVCs {
		existing := &corev1.PersistentVolumeClaim{}
		getErr := r.k8Client.Get(ctx, client.ObjectKey{Name: pvc.Name, Namespace: pvc.Namespace}, existing)
		if getErr == nil {
			continue
		}
		if !errors.IsNotFound(getErr) {
			return fmt.Errorf("failed to get PVC %s/%s: %w", pvc.Namespace, pvc.Name, getErr)
		}
		if createErr := r.k8Client.Create(ctx, pvc); createErr != nil && !errors.IsAlreadyExists(createErr) {
			return fmt.Errorf("failed to create PVC %s/%s: %w", pvc.Namespace, pvc.Name, createErr)
		}
		logger.Info("Created PVC for LakeFlow", "pvc", pvc.Name, "namespace", pvc.Namespace, "lakeflow", lw.Name)
	}

	return nil
}

// applyDesiredResources converges the LakeFlow's managed Argo resources to the
// desired state for the current spec. It is the single re-entrant apply path used
// for first creation, spec changes, and repair of missing/lost resources:
//
//  1. Clean up resources that belong to a previous trigger type (e.g. delete the
//     CronWorkflow when leaving schedule mode). A cleanup failure aborts before any
//     status is advanced, so the next reconcile retries the same step (no
//     "status advanced but stale scheduler still running" intermediate state).
//  2. Ensure shared storage (StorageClass/PVC) reflects the spec.
//  3. Resolve a stable WorkflowTemplate version and render the desired resources
//     pinned to it, so the template in status, the CronWorkflow ref, and any rerun
//     all resolve to the same version.
//  4. Create-or-update the resources in order (template first, then dependents).
//  5. Converge status references to the names actually applied.
func (r *reconcilerImpl) applyDesiredResources(ctx context.Context, lw *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) (*ReconcileResult, error) {
	oldTemplateName := existingLW.Status.WorkflowTemplate
	logger.Info("Applying desired resources",
		"lakeflow", lw.Name,
		"oldTemplate", oldTemplateName,
		"generation", lw.Generation,
		"observedGeneration", existingLW.Status.ObservedGeneration)

	// Step 1: Clean up resources that are no longer desired after trigger-type migration.
	if cleanupErr := r.cleanupObsoleteResources(ctx, lw, existingLW); cleanupErr != nil {
		logger.Error(cleanupErr, "Failed to clean up obsolete resources during trigger migration", "lakeflow", lw.Name)
		return errorResult(cleanupErr, "Failed to clean up obsolete resources: %v", cleanupErr), cleanupErr
	}

	// Step 1.5: Prune duplicate/stale managed CronWorkflows by listing actual cluster
	// state. This is defense-in-depth over the status-based cleanup above: it catches a
	// stale scheduler even when the status pointer was lost, and collapses duplicate
	// CronWorkflows that a concurrent/partial apply may have produced (only one may
	// exist per LakeFlow).
	if pruneErr := r.pruneManagedCronWorkflows(ctx, lw); pruneErr != nil {
		logger.Error(pruneErr, "Failed to prune duplicate CronWorkflows", "lakeflow", lw.Name)
		return errorResult(pruneErr, "Failed to prune duplicate CronWorkflows: %v", pruneErr), pruneErr
	}

	// Step 2: Ensure storage (StorageClass/PVC) reflects the spec before the Argo
	// resources that reference it are created/updated.
	if infraErr := r.applyInfra(ctx, lw); infraErr != nil {
		logger.Error(infraErr, "Failed to provision storage", "lakeflow", lw.Name)
		return errorResult(infraErr, "Failed to provision storage for LakeFlow: %v", infraErr), infraErr
	}

	// Step 3: Resolve the WorkflowTemplate version and render pinned to it.
	// For a fresh create there is no prior state; use the status template name as a
	// hint so a reconciled version is reused rather than reallocated.
	versionName, resolveErr := r.resolveTemplateVersion(ctx, lw, existingLW)
	if resolveErr != nil {
		logger.Error(resolveErr, "Failed to resolve WorkflowTemplate version", "lakeflow", lw.Name)
		return errorResult(resolveErr, "Failed to resolve WorkflowTemplate version: %v", resolveErr), resolveErr
	}
	argoResources, convertErr := r.workflowConverter.ConvertWithTemplateName(lw, r.config, versionName)
	if convertErr != nil {
		logger.Error(convertErr, "Failed to convert LakeFlow to Argo resources", "lakeflow", lw.Name)
		return errorResult(convertErr, "Failed to convert LakeFlow to Argo resources: %v", convertErr), convertErr
	}
	if argoResources.WorkflowTemplate == nil {
		err := fmt.Errorf("converter produced no WorkflowTemplate")
		return errorResult(err, "%v", err), err
	}
	templateContentHash := adapter.WorkflowTemplateContentHash(argoResources.WorkflowTemplate)
	if templateContentHash != "" {
		applyTemplateLabels(argoResources.WorkflowTemplate, templateContentHash)
	}

	// Immediate execution Workflows are one-time: do not update an existing workflow
	// instance (that would re-execute it). A Workflow is created only when the
	// LakeFlow has no recorded direct workflow yet; re-running is an explicit
	// retry/resubmit action.
	if argoResources.Workflow != nil && existingLW.Status.WorkflowName != "" {
		logger.Info("Skipping Workflow creation for update - immediate execution workflows are not re-created to prevent auto-restart",
			"existingWorkflow", existingLW.Status.WorkflowName,
			"reason", "Use retry/resubmit annotations to re-run with updated spec")
		argoResources.Workflow = nil
	}

	// Step 4: Create-or-update in deterministic order (template before dependents).
	result, processErr := r.processor.processResource(ctx, ResourceActionUpdated, lw, argoResources, r.processor.createOrUpdateArgoResource)
	if processErr != nil {
		logger.Error(processErr, "Failed to apply Argo resources",
			"lakeflow", lw.Name, "oldTemplate", oldTemplateName)
		return result, processErr
	}

	// Guarantee the applied template and CronWorkflow reference agree in status
	// even if one resource reported NoChange and was omitted from the map.
	if result.ResourceNames == nil {
		result.ResourceNames = make(map[string]string)
	}
	if _, ok := result.ResourceNames["WorkflowTemplate"]; !ok {
		result.ResourceNames["WorkflowTemplate"] = argoResources.WorkflowTemplate.Name
	}
	if argoResources.CronWorkflow != nil {
		if _, ok := result.ResourceNames["CronWorkflow"]; !ok {
			result.ResourceNames["CronWorkflow"] = argoResources.CronWorkflow.Name
		}
	}

	if oldTemplateName != "" && oldTemplateName != argoResources.WorkflowTemplate.Name {
		logger.Info("WorkflowTemplate version updated (old template preserved for history)",
			"lakeflow", lw.Name,
			"oldTemplate", oldTemplateName,
			"newTemplate", argoResources.WorkflowTemplate.Name,
			"note", "Old templates are kept subject to the template retention policy")
	}

	return result, nil
}

func determineTriggerClass(trigger v1alpha1.Trigger) workflowTriggerClass {
	if trigger.Schedule.Cron != "" {
		return triggerClassSchedule
	}
	if len(trigger.Depend.Workflows) > 0 {
		return triggerClassDependency
	}
	return triggerClassImmediate
}

// cleanupObsoleteResources deletes Argo resources that belong to the previous trigger type
// but are no longer needed after a trigger-type migration.
//
// IMPORTANT: We detect the previous trigger type from **status fields**, NOT from
// existingLW.Spec. Both lw and existingLW are fetched from the API server AFTER
// the user's spec update, so their Spec is identical. The status, however, still
// reflects the previous reconciliation cycle:
//   - status.cronWorkflow != "" → was previously scheduled
//   - status.workflowName != "" → was previously immediate/dependency
//
// The desired-state CronWorkflow is protected: it is never deleted here even if a
// stale status pointer still names it (defense-in-depth against mis-detection).
func (r *reconcilerImpl) cleanupObsoleteResources(ctx context.Context, desiredLW *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) error {
	newTriggerClass := determineTriggerClass(desiredLW.Spec.WorkflowTrigger)
	wasPreviouslyScheduled := existingLW.Status.CronWorkflow != ""

	// Leaving schedule mode: delete the old CronWorkflow to avoid stale scheduled executions.
	if wasPreviouslyScheduled && newTriggerClass != triggerClassSchedule {
		cronWorkflowName := existingLW.Status.CronWorkflow

		logger.Info("Trigger migration leaves schedule mode, deleting obsolete CronWorkflow",
			"lakeflow", desiredLW.Name,
			"namespace", desiredLW.Namespace,
			"newTriggerClass", newTriggerClass,
			"cronWorkflow", cronWorkflowName)

		cronWf := &argowfv1.CronWorkflow{}
		if err := r.resourceManager.Delete(ctx, cronWorkflowName, desiredLW.Namespace, cronWf); err != nil {
			if errors.IsNotFound(err) {
				logger.Info("Obsolete CronWorkflow already removed, continuing reconciliation",
					"cronWorkflow", cronWorkflowName,
					"lakeflow", desiredLW.Name)
				return nil
			}
			return fmt.Errorf("failed to delete obsolete CronWorkflow %s: %w", cronWorkflowName, err)
		}

		logger.Info("Deleted obsolete CronWorkflow after trigger migration",
			"cronWorkflow", cronWorkflowName,
			"lakeflow", desiredLW.Name)
	}

	return nil
}

// resolveTemplateVersion selects the WorkflowTemplate version name to render under.
// Content is the sole reuse criterion: the desired spec is hashed and an existing
// managed version is reused ONLY when its content matches exactly. This keeps
// re-entrant and concurrent reconciles (and retries after a partial failure)
// converging on one version instead of allocating a new one each attempt, while a
// genuinely changed topology always gets a fresh version — and crucially, a reused
// version always has identical content, so applying it never mutates a template that
// a live CronWorkflow or rerun still references.
//
// If no existing version matches, a new version strictly newer than every existing
// managed version is allocated. Old versions are never deleted here; the per-LakeFlow
// retention policy in the processor owns that.
func (r *reconcilerImpl) resolveTemplateVersion(ctx context.Context, lw *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) (string, error) {
	// Render a probe (unpinned) to compute the desired content hash.
	probe, err := r.workflowConverter.Convert(lw, r.config)
	if err != nil {
		return "", fmt.Errorf("failed to render WorkflowTemplate for version resolution: %w", err)
	}
	if probe.WorkflowTemplate == nil {
		return "", fmt.Errorf("converter produced no WorkflowTemplate for version resolution")
	}
	desiredHash := adapter.WorkflowTemplateContentHash(probe.WorkflowTemplate)

	versions, err := r.listManagedTemplateVersions(ctx, lw, existingLW)
	if err != nil {
		return "", err
	}

	var seenTimestamps []int64
	for _, v := range versions {
		seenTimestamps = append(seenTimestamps, adapter.GetTemplateTimestamp(v.Name))
	}

	// Reuse an existing version whose rendered content already matches the desired
	// spec. This covers a crash between create and status persist, and concurrent
	// reconcilers racing to create the same version.
	if desiredHash != "" {
		for _, v := range versions {
			if adapter.WorkflowTemplateContentHash(v) == desiredHash {
				logger.Info("Reusing existing WorkflowTemplate version with matching content",
					"lakeflow", lw.Name, "template", v.Name)
				return v.Name, nil
			}
		}
	}

	// Allocate a strictly newer version to avoid colliding with existing ones in
	// the same clock second (which would silently mutate a referenced template).
	newName := adapter.AllocateTemplateVersionName(lw.Name, time.Now().Unix(), seenTimestamps)
	logger.Info("Allocated new WorkflowTemplate version",
		"lakeflow", lw.Name, "template", newName,
		"existingVersions", len(versions))
	return newName, nil
}

// listManagedTemplateVersions returns this LakeFlow's operator-managed, version-shaped
// WorkflowTemplates for version resolution (rerun-scoped templates are excluded; they
// are owned by the rerun GC). The status template is consulted from the in-memory
// object rather than the informer-backed List cache so an interrupted apply (object
// persisted, status not yet refreshed in cache) still finds it by content and converges
// on the same version. Sorting is newest-first for deterministic iteration.
func (r *reconcilerImpl) listManagedTemplateVersions(ctx context.Context, lw *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) ([]*argowfv1.WorkflowTemplate, error) {
	list := &argowfv1.WorkflowTemplateList{}
	if err := r.resourceManager.List(ctx, lw.Namespace, list,
		client.MatchingLabels{
			v1alpha1.WorkflowNameLabel: lw.Name,
			v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
		},
	); err != nil {
		return nil, fmt.Errorf("failed to list WorkflowTemplates for version resolution: %w", err)
	}
	var versions []*argowfv1.WorkflowTemplate
	seen := make(map[string]struct{})
	for i := range list.Items {
		wt := &list.Items[i]
		if adapter.IsRerunTemplateName(wt.Name) {
			continue
		}
		seen[wt.Name] = struct{}{}
		versions = append(versions, wt)
	}

	// Augment with the status template when the List cache has not caught up yet.
	if existingLW.Status.WorkflowTemplate != "" && !adapter.IsRerunTemplateName(existingLW.Status.WorkflowTemplate) {
		if _, ok := seen[existingLW.Status.WorkflowTemplate]; !ok {
			wt := &argowfv1.WorkflowTemplate{}
			getErr := r.resourceManager.Get(ctx, existingLW.Status.WorkflowTemplate, lw.Namespace, wt)
			if getErr != nil && !errors.IsNotFound(getErr) {
				return nil, fmt.Errorf("failed to get status WorkflowTemplate %s: %w", existingLW.Status.WorkflowTemplate, getErr)
			}
			if getErr == nil {
				versions = append(versions, wt)
			}
		}
	}
	sortTemplatesNewestFirst(versions)
	return versions, nil
}

// ensureConverged audits already-reconciled resources for drift that does not
// increment metadata.generation and repairs it so the LakeFlow converges even when
// no new spec change triggers the full apply. It returns needApply=true when the
// caller should run the full desired-state apply. Otherwise it returns a NoChange
// result describing what, if anything, it repaired.
//
// Audited drift:
//   - A stale CronWorkflow left behind after leaving schedule mode (status no longer
//     records it, but the object still exists and keeps firing).
//   - Duplicate managed CronWorkflows (only one may exist per LakeFlow).
//   - A CronWorkflow referencing a template whose content no longer matches the spec
//     (a stale ref left over from an interrupted version switch).
//   - A status template whose content no longer matches the spec (e.g. status advanced
//     before the template was swapped); applying allocates a fresh version and repoints
//     both status and the CronWorkflow at it.
//   - A missing desired CronWorkflow (returns needApply so it is recreated).
func (r *reconcilerImpl) ensureConverged(ctx context.Context, lw *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) (*ReconcileResult, bool, error) {
	newTriggerClass := determineTriggerClass(lw.Spec.WorkflowTrigger)
	scheduled := newTriggerClass == triggerClassSchedule

	cronWorkflows, err := r.listManagedCronWorkflows(ctx, lw)
	if err != nil {
		return nil, false, err
	}

	// Determine the canonical CronWorkflow and delete any duplicates / stale ones.
	desiredCronName := lw.Name // RenderCronWorkflow names the CronWorkflow after the LakeFlow.
	var canonical *argowfv1.CronWorkflow
	for _, cw := range cronWorkflows {
		if scheduled && cw.Name == desiredCronName {
			canonical = cw
			continue
		}
		// Scheduled with an unexpected name is a duplicate; when not scheduled every
		// managed CronWorkflow is a stale leftover. Both must be removed.
		if delErr := r.deleteCronWorkflow(ctx, cw, lw); delErr != nil {
			return nil, false, delErr
		}
	}

	if !scheduled {
		// No compiled schedule is desired; nothing else to audit.
		return &ReconcileResult{
			Action:        ReconcileActionNoChange,
			Message:       "converged: no schedule resources desired",
			ResourceNames: r.statusResourceNames(lw, existingLW),
		}, false, nil
	}

	if canonical == nil {
		// Schedule desired but the CronWorkflow is missing — rebuild it.
		logger.Info("Scheduled LakeFlow is missing its CronWorkflow, rebuilding",
			"lakeflow", lw.Name)
		return &ReconcileResult{
			Action:  ReconcileActionUpdated,
			Message: "rebuild missing CronWorkflow",
		}, true, nil
	}

	// Compute the desired content hash so we can detect a status/template mismatch.
	probe, probeErr := r.workflowConverter.Convert(lw, r.config)
	if probeErr != nil {
		return nil, false, fmt.Errorf("failed to render WorkflowTemplate for convergence audit: %w", probeErr)
	}
	desiredHash := ""
	if probe.WorkflowTemplate != nil {
		desiredHash = adapter.WorkflowTemplateContentHash(probe.WorkflowTemplate)
	}

	// The status template must still describe the desired spec. If its content drifted
	// (status advanced ahead of a template swap, or an out-of-band edit), apply to
	// allocate a fresh, correct version and repoint status + CronWorkflow together.
	if desiredHash != "" && existingLW.Status.WorkflowTemplate != "" {
		statusTemplate := &argowfv1.WorkflowTemplate{}
		getErr := r.resourceManager.Get(ctx, existingLW.Status.WorkflowTemplate, lw.Namespace, statusTemplate)
		if getErr != nil && !errors.IsNotFound(getErr) {
			return nil, false, fmt.Errorf("failed to get status WorkflowTemplate %s: %w", existingLW.Status.WorkflowTemplate, getErr)
		}
		if getErr == nil && adapter.WorkflowTemplateContentHash(statusTemplate) != desiredHash {
			logger.Info("Status WorkflowTemplate content no longer matches desired spec, repairing version",
				"lakeflow", lw.Name,
				"statusTemplate", existingLW.Status.WorkflowTemplate)
			return &ReconcileResult{
				Action:  ReconcileActionUpdated,
				Message: "repair drifted status WorkflowTemplate version",
			}, true, nil
		}
	}

	// A CronWorkflow must reference the version recorded in status; if it points
	// elsewhere (e.g. a stale ref from before a version switch), repair by applying.
	statusTemplate := existingLW.Status.WorkflowTemplate
	if ref := canonical.Spec.WorkflowSpec.WorkflowTemplateRef; ref != nil && ref.Name != "" &&
		statusTemplate != "" && ref.Name != statusTemplate {
		logger.Info("CronWorkflow references a stale template version, repairing",
			"lakeflow", lw.Name,
			"cronTemplate", ref.Name,
			"statusTemplate", statusTemplate)
		return &ReconcileResult{
			Action:  ReconcileActionUpdated,
			Message: "repair stale CronWorkflow template reference",
		}, true, nil
	}

	// Converged. Report the resource names that actually exist in the cluster so status
	// adopts them: the canonical CronWorkflow name (which may differ from a stale status
	// pointer) and the status WorkflowTemplate version.
	return &ReconcileResult{
		Action:  ReconcileActionNoChange,
		Message: "No changes detected, resources are up to date",
		ResourceNames: map[string]string{
			"WorkflowTemplate": existingLW.Status.WorkflowTemplate,
			"CronWorkflow":     canonical.Name,
		},
	}, false, nil
}

// listManagedCronWorkflows lists the CronWorkflows labelled as managed by this
// LakeFlow.
func (r *reconcilerImpl) listManagedCronWorkflows(ctx context.Context, lw *v1alpha1.LakeFlow) ([]*argowfv1.CronWorkflow, error) {
	list := &argowfv1.CronWorkflowList{}
	if err := r.resourceManager.List(ctx, lw.Namespace, list,
		client.MatchingLabels{
			v1alpha1.WorkflowNameLabel: lw.Name,
			v1alpha1.ManagedByLabel:    v1alpha1.ManagerByValue,
		},
	); err != nil {
		return nil, fmt.Errorf("failed to list CronWorkflows for convergence audit: %w", err)
	}
	var cronWorkflows []*argowfv1.CronWorkflow
	for i := range list.Items {
		cronWorkflows = append(cronWorkflows, &list.Items[i])
	}
	return cronWorkflows, nil
}

// pruneManagedCronWorkflows deletes duplicate or stale (non-scheduled) managed
// CronWorkflows discovered by listing actual cluster state, keeping only the
// canonical CronWorkflow (named after the LakeFlow) when schedule mode is desired.
// It is the cluster-state counterpart of cleanupObsoleteResources and closes the gap
// where a stale scheduler survives a lost/blank status pointer.
func (r *reconcilerImpl) pruneManagedCronWorkflows(ctx context.Context, lw *v1alpha1.LakeFlow) error {
	scheduled := determineTriggerClass(lw.Spec.WorkflowTrigger) == triggerClassSchedule
	cronWorkflows, err := r.listManagedCronWorkflows(ctx, lw)
	if err != nil {
		return err
	}
	for _, cw := range cronWorkflows {
		if scheduled && cw.Name == lw.Name {
			continue // canonical CronWorkflow for schedule mode
		}
		if delErr := r.deleteCronWorkflow(ctx, cw, lw); delErr != nil {
			return delErr
		}
	}
	return nil
}

// deleteCronWorkflow deletes a managed CronWorkflow, tolerating an already-absent
// object. It returns an error so a failed delete aborts the reconcile and is
// retried (never leaving status advanced while the old schedule still runs).
func (r *reconcilerImpl) deleteCronWorkflow(ctx context.Context, cw *argowfv1.CronWorkflow, lw *v1alpha1.LakeFlow) error {
	if err := r.resourceManager.Delete(ctx, cw.Name, cw.Namespace, &argowfv1.CronWorkflow{}); err != nil {
		if errors.IsNotFound(err) {
			logger.Info("Managed CronWorkflow already removed", "cronWorkflow", cw.Name, "lakeflow", lw.Name)
			return nil
		}
		return fmt.Errorf("failed to delete managed CronWorkflow %s: %w", cw.Name, err)
	}
	logger.Info("Deleted managed CronWorkflow", "cronWorkflow", cw.Name, "lakeflow", lw.Name)
	return nil
}

// statusResourceNames derives the resource-name map from status for NoChange
// results so status update logic can keep references aligned to desired trigger.
// References that contradict the desired trigger are omitted so they are not re-adopted
// into status: a CronWorkflow is only reported for schedule mode (never after leaving
// it), and a direct Workflow is only reported for immediate mode.
func (r *reconcilerImpl) statusResourceNames(lw *v1alpha1.LakeFlow, existingLW *v1alpha1.LakeFlow) map[string]string {
	resourceNames := make(map[string]string)
	if existingLW.Status.WorkflowTemplate != "" {
		resourceNames["WorkflowTemplate"] = existingLW.Status.WorkflowTemplate
	}
	switch determineTriggerClass(lw.Spec.WorkflowTrigger) {
	case triggerClassSchedule:
		if existingLW.Status.CronWorkflow != "" {
			resourceNames["CronWorkflow"] = existingLW.Status.CronWorkflow
		}
	case triggerClassImmediate:
		if existingLW.Status.WorkflowName != "" {
			resourceNames["Workflow"] = existingLW.Status.WorkflowName
		}
	case triggerClassDependency:
		// Dependency mode has no operator-managed stable Workflow/CronWorkflow ref.
	}
	return resourceNames
}

// applyTemplateLabels stamps the content-hash label (used for version reuse) onto
// the rendered WorkflowTemplate. The timestamp label is already set by the renderer.
func applyTemplateLabels(wt *argowfv1.WorkflowTemplate, contentHash string) {
	labels := wt.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[v1alpha1.WorkflowTemplateContentHashLabel] = contentHash
	wt.SetLabels(labels)
}

// sortTemplatesNewestFirst orders templates by version timestamp (newest first),
// falling back to creation time for equal timestamps.
func sortTemplatesNewestFirst(templates []*argowfv1.WorkflowTemplate) {
	sort.SliceStable(templates, func(i, j int) bool {
		ti := adapter.GetTemplateTimestamp(templates[i].Name)
		tj := adapter.GetTemplateTimestamp(templates[j].Name)
		if ti != tj {
			return ti > tj
		}
		return templates[i].CreationTimestamp.After(templates[j].CreationTimestamp.Time)
	})
}
