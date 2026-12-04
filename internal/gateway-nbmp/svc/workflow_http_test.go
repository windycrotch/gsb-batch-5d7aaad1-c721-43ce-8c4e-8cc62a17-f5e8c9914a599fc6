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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	enginev1 "github.com/nagare-media/engine/api/v1alpha1"
	gwsvc "github.com/nagare-media/engine/internal/gateway-nbmp/svc"
	"github.com/nagare-media/engine/internal/pkg/mime"
	"github.com/nagare-media/engine/pkg/apis/meta"
	nbmphttpv2 "github.com/nagare-media/engine/pkg/nbmp/http/v2"
	nbmpsvcv2 "github.com/nagare-media/engine/pkg/nbmp/svc/v2"
	nbmpv2 "github.com/nagare-media/models.go/iso/nbmp/v2"
)

// newHTTPTestApp wires the exact middleware chain and routes used by
// internal/gateway-nbmp/controller.go (minus process-wide telemetry and
// server timeouts, which are irrelevant to request handling).
func newHTTPTestApp(t *testing.T, svc nbmpsvcv2.WorkflowService) *fiber.App {
	t.Helper()
	chain := nbmpsvcv2.WorkflowDefaulterSpecMiddleware(
		nbmpsvcv2.WorkflowValidatorSpecLaxMiddleware(
			gwsvc.WorkflowValidatorMiddleware(svc),
		),
	)
	app := fiber.New(fiber.Config{
		DisableStartupMessage: true,
		CaseSensitive:         true,
	})
	nbmphttpv2.WorkflowAPI(&enginev1.WebserverConfig{}, chain).MountTo(app.Group("/v2/workflows"))
	return app
}

func wddRequest(t *testing.T, app *fiber.App, method, target string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, target, reader)
	req.Header.Set("Accept", mime.ApplicationMPEG_NBMP_WDD_JSON)
	if body != nil {
		req.Header.Set("Content-Type", mime.ApplicationMPEG_NBMP_WDD_JSON)
	}
	resp, err := app.Test(req, 15000)
	if err != nil {
		t.Fatalf("fiber app.Test: %v", err)
	}
	return resp
}

func rawWDDRequest(t *testing.T, app *fiber.App, method, target, rawBody, contentType string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader([]byte(rawBody)))
	req.Header.Set("Accept", mime.ApplicationMPEG_NBMP_WDD_JSON)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := app.Test(req, 15000)
	if err != nil {
		t.Fatalf("fiber app.Test: %v", err)
	}
	return resp
}

func decodeWDDResponse(t *testing.T, resp *http.Response) *nbmpv2.Workflow {
	t.Helper()
	defer resp.Body.Close()
	var w nbmpv2.Workflow
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&w); err != nil {
		t.Fatalf("decode WDD response (status %d): %v", resp.StatusCode, err)
	}
	return &w
}

func TestHTTP_WorkflowCRUD_PreservesRoutesAndDocumentFormat(t *testing.T) {
	svc, _, _ := newTestService(t)
	app := newHTTPTestApp(t, svc)
	const id = "http-crud"

	// Create (POST collection -> 201 + Location + WDD body)
	createWDD := buildWDD(id, "http created", "", []wddTask{{id: "h1"}, {id: "h2"}})
	resp := wddRequest(t, app, http.MethodPost, "/v2/workflows", createWDD)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != mime.ApplicationMPEG_NBMP_WDD_JSON {
		t.Fatalf("POST Content-Type = %q, want %q", ct, mime.ApplicationMPEG_NBMP_WDD_JSON)
	}
	if loc := resp.Header.Get("Location"); loc == "" || !bytes.HasSuffix([]byte(loc), []byte("/v2/workflows/"+id)) {
		t.Fatalf("POST Location = %q, want suffix /v2/workflows/%s", loc, id)
	}
	created := decodeWDDResponse(t, resp)
	if created.General.ID != id {
		t.Fatalf("created body id = %q", created.General.ID)
	}

	// Read
	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	got := decodeWDDResponse(t, resp)
	if ids := wddTaskIDs(got); !reflectDeepEqual(ids, []string{"h1", "h2"}) {
		t.Fatalf("GET ids = %v, want [h1 h2]", ids)
	}

	// Update (PATCH -> 200 with the new document)
	updateWDD := buildWDD(id, "http updated", "", []wddTask{{id: "h1"}, {id: "h3"}})
	resp = wddRequest(t, app, http.MethodPatch, "/v2/workflows/"+id, updateWDD)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status = %d, want 200", resp.StatusCode)
	}
	updated := decodeWDDResponse(t, resp)
	if updated.General.Name != "http updated" {
		t.Fatalf("PATCH response name = %q", updated.General.Name)
	}
	if ids := wddTaskIDs(updated); !reflectDeepEqual(ids, []string{"h1", "h3"}) {
		t.Fatalf("PATCH response ids = %v, want [h1 h3]", ids)
	}

	// PUT is the same update route per existing API contract
	putWDD := buildWDD(id, "http put", "", []wddTask{{id: "p1"}})
	resp = wddRequest(t, app, http.MethodPut, "/v2/workflows/"+id, putWDD)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200", resp.StatusCode)
	}
	decodeWDDResponse(t, resp)

	// Delete -> 200, subsequent GET -> 404
	resp = wddRequest(t, app, http.MethodDelete, "/v2/workflows/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", resp.StatusCode)
	}
	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after delete status = %d, want 404", resp.StatusCode)
	}

	// Unknown JSON fields are still rejected with 400 (existing strict decoding)
	bad := `{"general":{"id":"x"},"unexpected-field":1}`
	resp = rawWDDRequest(t, app, http.MethodPost, "/v2/workflows", bad, mime.ApplicationMPEG_NBMP_WDD_JSON)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown-field POST status = %d, want 400", resp.StatusCode)
	}
}

func TestHTTP_UpdateFailure_ErrorStatusAndGETStateStayConsistent(t *testing.T) {
	svc, sc, raw := newTestService(t)
	app := newHTTPTestApp(t, svc)
	const id = "http-atomic"

	// Establish the old state through the real HTTP route.
	oldWDD := buildWDD(id, "http old", "", []wddTask{{id: "old-a"}, {id: "old-b"}})
	resp := wddRequest(t, app, http.MethodPost, "/v2/workflows", oldWDD)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("setup POST status = %d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()

	// Make the Workflow commit fail; the service must roll the task set back.
	sc.updateHook = func(_ context.Context, obj client.Object) error {
		if wf, ok := obj.(*enginev1.Workflow); ok && wf.Name == id {
			return errInjectedFailure
		}
		return nil
	}

	newWDD := buildWDD(id, "http new", "", []wddTask{
		{id: "new-a"}, {id: "new-b"}, {id: "new-c"},
	})
	resp = wddRequest(t, app, http.MethodPatch, "/v2/workflows/"+id, newWDD)
	if resp.StatusCode < 500 || resp.StatusCode >= 600 {
		t.Fatalf("failed PATCH status = %d, want 5xx", resp.StatusCode)
	}
	resp.Body.Close()

	// Caller observation via GET must match the restored cluster state.
	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after failed update status = %d", resp.StatusCode)
	}
	observed := decodeWDDResponse(t, resp)
	if ids := wddTaskIDs(observed); !reflectDeepEqual(ids, []string{"old-a", "old-b"}) {
		t.Fatalf("GET after failed PATCH ids = %v, want old [old-a old-b]", ids)
	}
	if observed.General.Name != "http old" {
		t.Fatalf("GET name after failed PATCH = %q, want http old", observed.General.Name)
	}

	st := collectCluster(t, raw)
	if names := taskNames(st); !reflectDeepEqual(names, []string{"old-a", "old-b"}) {
		t.Fatalf("cluster after failed PATCH tasks = %v, want [old-a old-b]", names)
	}

	// Retry with the same WDD after the fault is gone -> 200 and new state.
	sc.updateHook = nil
	retry := buildWDD(id, "http new", "", []wddTask{{id: "new-a"}, {id: "new-b"}, {id: "new-c"}})
	resp = wddRequest(t, app, http.MethodPatch, "/v2/workflows/"+id, retry)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("retry PATCH status = %d body=%s", resp.StatusCode, body)
	}
	resp.Body.Close()

	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	got := decodeWDDResponse(t, resp)
	if ids := wddTaskIDs(got); !reflectDeepEqual(ids, []string{"new-a", "new-b", "new-c"}) {
		t.Fatalf("GET after retry ids = %v, want new set", ids)
	}
}

func TestHTTP_UpdateDeletingWorkflow_ReturnsConflict(t *testing.T) {
	const id = "http-deleting"

	deletingWF := &enginev1.Workflow{
		ObjectMeta: metav1.ObjectMeta{
			Name:              id,
			Finalizers:        []string{enginev1.WorkflowProtectionFinalizer},
			DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
		},
		Spec: enginev1.WorkflowSpec{
			HumanReadable: &enginev1.HumanReadableWorkflowDescription{Name: ptr.To("deleting")},
		},
	}
	oldTask := &enginev1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name: "doomed",
			Labels: map[string]string{
				enginev1.WorkflowNamespaceLabel: testNamespace,
				enginev1.WorkflowNameLabel:      id,
			},
		},
		Spec: enginev1.TaskSpec{WorkflowRef: meta.LocalObjectReference{Name: id}},
	}
	svc, _, _ := newTestService(t, deletingWF, oldTask)
	app := newHTTPTestApp(t, svc)

	updateWDD := buildWDD(id, "revive attempt", "", []wddTask{{id: "intruder"}})
	resp := wddRequest(t, app, http.MethodPatch, "/v2/workflows/"+id, updateWDD)
	if resp.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("PATCH deleting workflow status = %d body=%s, want 409", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != mime.ApplicationMPEG_NBMP_WDD_JSON {
		t.Fatalf("409 Content-Type = %q, want WDD mime", ct)
	}
	body := decodeWDDResponse(t, resp)
	if body.General.ID != id {
		t.Fatalf("409 body id = %q, want %q (request WDD is echoed)", body.General.ID, id)
	}

	// The deleting workflow and its task remain untouched and observable.
	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET deleting workflow status = %d", resp.StatusCode)
	}
	got := decodeWDDResponse(t, resp)
	if ids := wddTaskIDs(got); !reflectDeepEqual(ids, []string{"doomed"}) {
		t.Fatalf("GET deleting workflow ids = %v, want [doomed]", ids)
	}
}

func TestHTTP_UpdateCommitConflict_Returns409(t *testing.T) {
	svc, sc, _ := newTestService(t)
	app := newHTTPTestApp(t, svc)
	const id = "http-commit-conflict"

	resp := wddRequest(t, app, http.MethodPost, "/v2/workflows",
		buildWDD(id, "old", "", []wddTask{{id: "o1"}}))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup POST status = %d", resp.StatusCode)
	}
	resp.Body.Close()

	sc.updateHook = func(_ context.Context, obj client.Object) error {
		if wf, ok := obj.(*enginev1.Workflow); ok && wf.Name == id {
			return apierrors.NewConflict(enginev1.Resource("workflows"), id, errInjectedFailure)
		}
		return nil
	}

	resp = wddRequest(t, app, http.MethodPatch, "/v2/workflows/"+id,
		buildWDD(id, "new", "", []wddTask{{id: "n1"}}))
	if resp.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("PATCH conflict status = %d body=%s, want 409", resp.StatusCode, body)
	}
	resp.Body.Close()

	resp = wddRequest(t, app, http.MethodGet, "/v2/workflows/"+id, nil)
	got := decodeWDDResponse(t, resp)
	if ids := wddTaskIDs(got); !reflectDeepEqual(ids, []string{"o1"}) {
		t.Fatalf("GET after conflict ids = %v, want [o1]", ids)
	}
}

func reflectDeepEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
