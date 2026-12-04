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

package svc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	nbmpconvv2 "github.com/nagare-media/engine/internal/pkg/nbmpconv/v2"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

// ErrUpdateNotApplied marks an Update/Create that did not reach the desired
// state. When an *UpdateNotAppliedError is returned with an empty
// RollbackErrs slice the cluster has been restored to the exact state the
// operation started from; the caller may safely retry the same WDD.
var ErrUpdateNotApplied = errors.New("gateway-nbmp: workflow update did not take effect")

// UpdateNotAppliedError describes a multi-resource workflow mutation that
// aborted before becoming the new desired state.
type UpdateNotAppliedError struct {
	// WorkflowID is the ID of the affected Workflow.
	WorkflowID string

	// Cause is the error that aborted the mutation. It may itself be a
	// Kubernetes API status error (e.g. Conflict).
	Cause error

	// RollbackErrs contains compensation errors encountered while restoring
	// the pre-operation state. If empty, rollback succeeded and the cluster
	// matches the snapshot taken before the operation.
	RollbackErrs []error
}

var _ error = &UpdateNotAppliedError{}

// Is makes errors.Is(err, ErrUpdateNotApplied) true for every aborted
// mutation, including cases where rollback itself failed.
func (e *UpdateNotAppliedError) Is(target error) bool {
	return target == ErrUpdateNotApplied
}

func (e *UpdateNotAppliedError) Error() string {
	if len(e.RollbackErrs) > 0 {
		return fmt.Sprintf("%s: workflow mutation failed: %v; automatic rollback also failed: %v",
			e.WorkflowID, e.Cause, errors.Join(e.RollbackErrs...))
	}
	return fmt.Sprintf("%s: workflow mutation aborted; previous complete state was restored: %v",
		e.WorkflowID, e.Cause)
}

// Unwrap exposes both the triggering cause and any rollback failures so that
// errors.As / apierrors.IsConflict keep working through this error.
func (e *UpdateNotAppliedError) Unwrap() error {
	return errors.Join(append([]error{e.Cause}, e.RollbackErrs...)...)
}

// workflowLockRegistry keeps one mutex per Workflow ID. It makes the
// read-plan-apply-commit critical section of an Update (and Delete)
// exclusive for the same Workflow within a gateway process. The Kubernetes
// resource versions used on every write provide the equivalent optimistic
// concurrency guard for multiple gateway replicas and external writers.
type workflowLockRegistry struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newWorkflowLockRegistry() *workflowLockRegistry {
	return &workflowLockRegistry{
		locks: make(map[string]*sync.Mutex),
	}
}

// mutex returns the per-workflow mutex, creating it on first use.
func (r *workflowLockRegistry) mutex(id string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.locks[id]
	if !ok {
		m = &sync.Mutex{}
		r.locks[id] = m
	}
	return m
}

// desiredWorkflowState is the fully converted target state of one WDD.
type desiredWorkflowState struct {
	workflow *enginev1.Workflow
	tasks    []enginev1.Task
}

// workflowSnapshot is the complete pre-update state used as the rollback
// baseline. All objects are deep copies so later mutations cannot affect it.
type workflowSnapshot struct {
	workflow  *enginev1.Workflow
	tasks     map[string]*enginev1.Task
	taskNames []string // sorted task names
}

// mutationJournal records compensation actions for every successfully
// applied write. Rollback replays them in reverse order.
type mutationJournal struct {
	undos []func(context.Context) error
}

func newMutationJournal() *mutationJournal {
	return &mutationJournal{}
}

func (j *mutationJournal) record(undo func(context.Context) error) {
	j.undos = append(j.undos, undo)
}

// rollback runs all recorded compensations in LIFO order. NotFound errors
// from compensating deletes are ignored. It returns the non-NotFound
// compensation errors; an empty slice means the baseline was restored.
func (j *mutationJournal) rollback(ctx context.Context) []error {
	var errs []error
	for i := len(j.undos) - 1; i >= 0; i-- {
		if err := j.undos[i](ctx); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			errs = append(errs, err)
		}
	}
	return errs
}

// convertDesired transforms the NBMP WDD into the Kubernetes Workflow and
// Task resources. It is a pure operation: conversion errors are returned
// before any cluster state is read or written.
func (s *workflowService) convertDesired(wf *nbmpv2.Workflow) (*desiredWorkflowState, error) {
	wNew := &enginev1.Workflow{}
	convw := nbmpconvv2.NewWDDToWorkflowConverter(wf)
	if err := convw.Convert(wNew); err != nil {
		return nil, err
	}

	tsksNew := make([]enginev1.Task, 0)
	convtsks := nbmpconvv2.NewWDDToTasksConverter(
		s.k8s.Scheme(),
		s.cfg.Kubernetes.GPUResourceName,
		wf,
	)
	if err := convtsks.Convert(&tsksNew); err != nil {
		return nil, err
	}

	return &desiredWorkflowState{workflow: wNew, tasks: tsksNew}, nil
}

// loadSnapshot reads the current Workflow and all Tasks owned (by labels)
// by the Workflow.
func (s *workflowService) loadSnapshot(ctx context.Context, wf *nbmpv2.Workflow) (*workflowSnapshot, error) {
	wOld := &enginev1.Workflow{}
	if err := s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, wOld); err != nil {
		return nil, err
	}
	wOld = wOld.DeepCopy()

	tsksOld := &enginev1.TaskList{}
	sel := client.MatchingLabels{}
	s.setCommonLabels(sel, wf)
	if err := s.k8s.List(ctx, tsksOld, sel); err != nil {
		return nil, err
	}

	snap := &workflowSnapshot{
		workflow: wOld,
		tasks:    make(map[string]*enginev1.Task, len(tsksOld.Items)),
	}
	for i := range tsksOld.Items {
		t := tsksOld.Items[i].DeepCopy()
		snap.tasks[t.Name] = t
		snap.taskNames = append(snap.taskNames, t.Name)
	}
	sort.Strings(snap.taskNames)

	return snap, nil
}

// Update applies a WDD as one convergent unit:
//
//   - the desired Workflow and Task set is converted and diffed against a
//     complete snapshot of the current state;
//   - all writes for the same Workflow are serialized per process and every
//     write carries the resource version of the snapshot it was based on;
//   - task changes are applied first and the Workflow root object is written
//     last as the commit point;
//   - if any step fails, the journaled compensations restore the snapshot and
//     the caller receives an *UpdateNotAppliedError (or a Conflict status
//     error for concurrent/terminating workflows);
//   - a retry with the same WDD recomputes the diff against the restored or
//     committed state and therefore converges without accumulating or
//     dropping resources.
func (s *workflowService) Update(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("update workflow")

	id := wf.General.ID

	// Conversion happens before taking the lock or touching the cluster.
	desired, err := s.convertDesired(wf)
	if err != nil {
		return err
	}

	// Fast-fail concurrent updates of the same Workflow instead of letting
	// their multi-resource writes interleave. The loser gets an explicit
	// Conflict; it may retry after the winner has committed.
	lock := s.locks.mutex(id)
	if !lock.TryLock() {
		return apierrors.NewConflict(enginev1.Resource("workflows"), id,
			errors.New("another workflow update is already in progress"))
	}
	defer lock.Unlock()

	snap, err := s.loadSnapshot(ctx, wf)
	if err != nil {
		return err
	}

	// A Workflow that has entered the deletion flow must never be pulled
	// back into an available state by an update.
	if !snap.workflow.DeletionTimestamp.IsZero() {
		return apierrors.NewConflict(enginev1.Resource("workflows"), id,
			fmt.Errorf("workflow is terminating (deletionTimestamp set); update rejected"))
	}

	newByName := make(map[string]*enginev1.Task, len(desired.tasks))
	for i := range desired.tasks {
		t := &desired.tasks[i]
		newByName[t.Name] = t
	}
	newNames := make([]string, 0, len(newByName))
	for name := range newByName {
		newNames = append(newNames, name)
	}
	sort.Strings(newNames)

	journal := newMutationJournal()

	// 1. Remove Tasks that are no longer part of the WDD.
	for _, name := range snap.taskNames {
		if _, keep := newByName[name]; keep {
			continue
		}
		if err := journal.deleteTask(ctx, s.k8s, snap.tasks[name]); err != nil {
			return s.abortMutation(ctx, id, err, journal)
		}
	}

	// 2. Create Tasks introduced by the WDD (sorted for deterministic order).
	for _, name := range newNames {
		if _, exists := snap.tasks[name]; exists {
			continue
		}
		tNew := newByName[name]
		s.setCommonLabels(tNew.Labels, wf)
		if err := journal.createTask(ctx, s.k8s, tNew); err != nil {
			return s.abortMutation(ctx, id, err, journal)
		}
	}

	// 3. Update Tasks present in both descriptions, using the snapshot
	//    resource version for optimistic concurrency.
	for _, name := range newNames {
		tOld, exists := snap.tasks[name]
		if !exists {
			continue
		}
		tNew := newByName[name]
		tNew.SetResourceVersion(tOld.GetResourceVersion())
		s.setCommonLabels(tNew.Labels, wf)
		if err := journal.updateTask(ctx, s.k8s, tOld, tNew); err != nil {
			return s.abortMutation(ctx, id, err, journal)
		}
	}

	// 4. Commit the Workflow root object last. Its resource version is the
	//    snapshot version, so a concurrent writer (another gateway replica or
	//    an external client) makes this call fail with Conflict and the
	//    task changes are rolled back.
	wNew := desired.workflow
	wNew.SetResourceVersion(snap.workflow.GetResourceVersion())
	if err := journal.updateWorkflow(ctx, s.k8s, snap.workflow, wNew); err != nil {
		return s.abortMutation(ctx, id, err, journal)
	}

	// Return the latest converged version (same response construction as before).
	return s.Retrieve(ctx, wf)
}

// abortMutation rolls back all applied writes and returns the caller-facing
// error that makes the non-effect explicit.
func (s *workflowService) abortMutation(ctx context.Context, id string, cause error, journal *mutationJournal) error {
	l := log.FromContext(ctx, "workflowID", id)

	rollbackErrs := journal.rollback(ctx)
	if len(rollbackErrs) > 0 {
		l.Error(cause, "workflow mutation failed and rollback reported errors",
			"rollbackErrors", rollbackErrs)
		return &UpdateNotAppliedError{
			WorkflowID:   id,
			Cause:        cause,
			RollbackErrs: rollbackErrs,
		}
	}

	l.Info("workflow mutation aborted; previous complete state restored", "cause", cause)
	return &UpdateNotAppliedError{
		WorkflowID: id,
		Cause:      cause,
	}
}

// createTask applies a Task create and records the compensating delete.
func (j *mutationJournal) createTask(ctx context.Context, c client.Client, t *enginev1.Task) error {
	if err := c.Create(ctx, t); err != nil {
		return err
	}
	j.record(func(ctx context.Context) error {
		return ignoreNotFound(c.Delete(ctx, t))
	})
	return nil
}

// deleteTask applies a Task delete and records compensation that recreates
// the exact snapshot object.
func (j *mutationJournal) deleteTask(ctx context.Context, c client.Client, tOld *enginev1.Task) error {
	if err := c.Delete(ctx, tOld); err != nil {
		return err
	}
	restore := resetForCreate(tOld.DeepCopy())
	j.record(func(ctx context.Context) error {
		return c.Create(ctx, restore)
	})
	return nil
}

// updateTask applies a Task update with the snapshot resource version and
// records compensation that restores the old content at the new current
// resource version.
func (j *mutationJournal) updateTask(ctx context.Context, c client.Client, tOld, tNew *enginev1.Task) error {
	if err := c.Update(ctx, tNew); err != nil {
		return err
	}
	restore := tOld.DeepCopy()
	// tNew carries the resource version assigned by the successful update,
	// which is the version currently stored.
	restore.SetResourceVersion(tNew.GetResourceVersion())
	j.record(func(ctx context.Context) error {
		return c.Update(ctx, restore)
	})
	return nil
}

// updateWorkflow applies the Workflow commit and records compensation that
// restores the snapshot Workflow.
func (j *mutationJournal) updateWorkflow(ctx context.Context, c client.Client, wOld, wNew *enginev1.Workflow) error {
	if err := c.Update(ctx, wNew); err != nil {
		return err
	}
	restore := wOld.DeepCopy()
	restore.SetResourceVersion(wNew.GetResourceVersion())
	j.record(func(ctx context.Context) error {
		return c.Update(ctx, restore)
	})
	return nil
}

// resetForCreate strips server-assigned metadata that must not be sent on a
// Create request (resource version, UID, creation timestamp).
func resetForCreate(obj client.Object) client.Object {
	obj.SetResourceVersion("")
	obj.SetUID("")
	obj.SetCreationTimestamp(metav1.Time{})
	return obj
}
