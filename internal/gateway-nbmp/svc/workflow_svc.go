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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	nbmpconvv2 "github.com/nagare-media/engine/internal/pkg/nbmpconv/v2"
	nbmpsvcv2 "github.com/nagare-media/engine/pkg/nbmp/svc/v2"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

// +kubebuilder:rbac:groups=engine.nagare.media,resources=tasks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=engine.nagare.media,resources=workflows,verbs=get;list;watch;create;update;patch;delete

type workflowService struct {
	cfg *enginev1.GatewayNBMPWorkflowServiceConfig
	k8s client.Client

	// locks serializes mutating operations for the same Workflow inside this
	// gateway process. Cross-replica coordination is provided by Kubernetes
	// resource versions (optimistic concurrency) on the Workflow and Task
	// objects.
	locks *workflowLockRegistry
}

var _ nbmpsvcv2.WorkflowService = &workflowService{}

func NewWorkflowService(cfg *enginev1.GatewayNBMPWorkflowServiceConfig, k8sClient client.Client) *workflowService {
	return &workflowService{
		cfg:   cfg,
		k8s:   k8sClient,
		locks: newWorkflowLockRegistry(),
	}
}

func (s *workflowService) Create(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("create workflow")

	// convert to Kubernetes resources (pure transformation, no cluster side effects)
	desired, err := s.convertDesired(wf)
	if err != nil {
		return err
	}

	lock := s.locks.mutex(wf.General.ID)
	lock.Lock()
	defer lock.Unlock()

	journal := newMutationJournal()

	// create Workflow resource
	w := desired.workflow
	if err := s.k8s.Create(ctx, w); err != nil {
		return err
	}
	journal.record(func(ctx context.Context) error {
		return ignoreNotFound(s.k8s.Delete(ctx, w))
	})

	// create Task resources
	for i := range desired.tasks {
		t := &desired.tasks[i]
		s.setCommonLabels(t.Labels, wf)
		if err := s.k8s.Create(ctx, t); err != nil {
			return s.abortMutation(ctx, wf.General.ID, err, journal)
		}
		journal.record(func(ctx context.Context) error {
			return ignoreNotFound(s.k8s.Delete(ctx, t))
		})
	}

	// return latest version
	return s.Retrieve(ctx, wf)
}

func (s *workflowService) Delete(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("delete workflow")

	// convert to Kubernetes resources
	w := &enginev1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name: wf.General.ID,
		},
	}

	// serialize against an in-flight Update of the same Workflow so that a
	// deletion cannot interleave with the multi-resource update. The
	// DeletionTimestamp guard in Update additionally prevents an update from
	// reviving a Workflow that has already entered the deletion flow.
	lock := s.locks.mutex(wf.General.ID)
	lock.Lock()
	defer lock.Unlock()

	// delete Kubernetes resources
	// Tasks have a owner reference and will be deleted automatically
	if err := s.k8s.Delete(ctx, w); err != nil {
		return err
	}

	return nil
}

func (s *workflowService) Retrieve(ctx context.Context, wf *nbmpv2.Workflow) error {
	l := log.FromContext(ctx, "workflowID", wf.General.ID)
	l.V(1).Info("retrieve workflow")

	// retrieve Kubernetes resources
	w := enginev1.Workflow{}
	err := s.k8s.Get(ctx, client.ObjectKey{Name: wf.General.ID}, &w)
	if err != nil {
		return err
	}

	tsks := &enginev1.TaskList{}
	sel := client.MatchingLabels{}
	s.setCommonLabels(sel, wf)
	err = s.k8s.List(ctx, tsks, sel)
	if err != nil {
		return err
	}

	// convert to NBMP workflow description document
	wfNew := nbmpv2.Workflow{}
	convw := nbmpconvv2.NewWorkflowToWDDConverter(&w)
	if err := convw.Convert(&wfNew); err != nil {
		return err
	}

	convtsks := nbmpconvv2.NewTasksToWDDConverter(
		s.cfg.Kubernetes.GPUResourceName,
		tsks.Items,
	)
	if err := convtsks.Convert(&wfNew); err != nil {
		return err
	}

	*wf = wfNew

	return nil
}

func (s *workflowService) setCommonLabels(labels map[string]string, wf *nbmpv2.Workflow) {
	labels[enginev1.WorkflowNamespaceLabel] = s.cfg.Kubernetes.Namespace
	labels[enginev1.WorkflowNameLabel] = wf.General.ID
}

// ignoreNotFound treats a NotFound error as success for compensation
// operations (e.g. deleting a resource that was already removed).
func ignoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
