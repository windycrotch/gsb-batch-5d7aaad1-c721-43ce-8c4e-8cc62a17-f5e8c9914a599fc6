// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package filters_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"

	"github.com/gardener/oidc-webhook-authenticator/internal/filters"
	"github.com/gardener/oidc-webhook-authenticator/internal/lifecycle"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Shutdown gate filter", func() {
	testHandler := func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte("ok"))
		Expect(err).ToNot(HaveOccurred())
	}

	It("should pass requests through while the process is running", func() {
		gate := lifecycle.NewGate()
		h := filters.WithShutdownGate(gate, http.HandlerFunc(testHandler))
		req := httptest.NewRequest("POST", "/validate-token", nil)
		recorder := httptest.NewRecorder()

		h.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.Bytes()).To(Equal([]byte("ok")))
	})

	It("should reject new requests with 503 after shutdown started", func() {
		gate := lifecycle.NewGate()
		var downstreamCalls atomic.Int32
		h := filters.WithShutdownGate(gate, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			downstreamCalls.Add(1)
			testHandler(w, nil)
		}))

		gate.MarkShuttingDown()

		req := httptest.NewRequest("POST", "/validate-token", nil)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.Bytes()).To(Equal([]byte(`{"code":503,"message":"server is shutting down"}`)))
		Expect(recorder.Result().Header["Content-Type"]).To(Equal([]string{"application/json"}))
		Expect(downstreamCalls.Load()).To(BeZero())
	})

	It("should treat a nil gate as never shutting down", func() {
		h := filters.WithShutdownGate(nil, http.HandlerFunc(testHandler))
		req := httptest.NewRequest("POST", "/validate-token", nil)
		recorder := httptest.NewRecorder()

		h.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusOK))
	})
})
