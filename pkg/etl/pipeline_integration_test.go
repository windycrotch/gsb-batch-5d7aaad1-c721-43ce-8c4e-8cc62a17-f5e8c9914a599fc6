package etl

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/database"
)

// fakeReceitaServer stands in for the Receita Federal share: it serves a
// month listing, a zip listing for that month, and one small zip containing
// a CNAE CSV — enough to drive the whole pipeline (crawl → download →
// extract → import → record) without any real external download.
func fakeReceitaServer(t *testing.T) *httptest.Server {
	t.Helper()

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("F.K03200$Z.D60711.CNAECSV")
	if err != nil {
		t.Fatalf("creating zip entry: %v", err)
	}
	_, _ = w.Write([]byte("\"6201500\";\"DESENVOLVIMENTO DE PROGRAMAS DE COMPUTADOR SOB ENCOMENDA\"\n\"6202300\";\"SUPORTE TECNICO EM INFORMATICA\"\n"))
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip: %v", err)
	}
	zipBytes := zipBuf.Bytes()

	mux := http.NewServeMux()
	// PROPFIND gets a 405 everywhere so the crawler takes its GET fallback —
	// the fake speaks plain HTTP, not WebDAV.
	mux.HandleFunc("/webdav/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		fmt.Fprint(w, `<html><body><a href="2026-10/">2026-10</a> <a href="2026-11/">2026-11</a></body></html>`)
	})
	mux.HandleFunc("/webdav/2026-11/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		fmt.Fprint(w, `<html><body><a href="Cnaes.zip">Cnaes.zip</a></body></html>`)
	})
	mux.HandleFunc("/webdav/2026-11/Cnaes.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(zipBytes)))
		w.Write(zipBytes)
	})

	return httptest.NewServer(mux)
}

// TestPipelineRunLifecycleEndToEnd drives a full run against the fake
// Receita server and a local SQLite database, and asserts the run converges
// to success with its lifecycle timestamps recorded and the file marked as
// processed — the same state the dashboard/API exposes.
func TestPipelineRunLifecycleEndToEnd(t *testing.T) {
	server := fakeReceitaServer(t)
	defer server.Close()

	tmp := t.TempDir()
	cfg := &config.Config{
		DBDriver:        "sqlite",
		DBFile:          filepath.Join(tmp, "cnpj.sqlite"),
		OutputDir:       filepath.Join(tmp, "zip"),
		ExtractedDir:    filepath.Join(tmp, "extracted"),
		BaseURL:         server.URL + "/webdav/",
		DownloadWorkers: 1,
		ImportWorkers:   1,
		BatchSize:       100,
		AutoCleanup:     true,
	}
	for _, dir := range []string{cfg.OutputDir, cfg.ExtractedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}

	db, err := database.NewDBDriver(cfg)
	if err != nil {
		t.Fatalf("creating db driver: %v", err)
	}
	if err := db.Connect(); err != nil {
		t.Fatalf("connecting db: %v", err)
	}
	defer db.Close()
	if err := db.InitSchema(); err != nil {
		t.Fatalf("initializing schema: %v", err)
	}

	pipeline := NewPipeline(cfg, db, nil, nil)
	manager := NewRunManager(pipeline.Run)

	accepted, err := manager.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}

	if !manager.Wait(60 * time.Second) {
		t.Fatal("pipeline run did not finish within 60s")
	}

	run := manager.Get(accepted.ID)
	if run == nil {
		t.Fatalf("run %s not found after completion", accepted.ID)
	}
	if run.Status != RunStatusSuccess {
		t.Fatalf("expected success, got %q (error: %q)", run.Status, run.Error)
	}
	if run.StartedAt == nil || run.FinishedAt == nil {
		t.Fatalf("terminal run must record start and end times: %+v", run)
	}
	if !run.FinishedAt.After(run.QueuedAt) && !run.FinishedAt.Equal(run.QueuedAt) {
		t.Errorf("FinishedAt (%v) should not precede QueuedAt (%v)", run.FinishedAt, run.QueuedAt)
	}

	processed, err := db.IsFileProcessed("2026-11", "Cnaes.zip")
	if err != nil {
		t.Fatalf("checking processed file: %v", err)
	}
	if !processed {
		t.Error("Cnaes.zip should be recorded as processed for 2026-11")
	}

	month, err := db.GetLatestProcessedMonth()
	if err != nil {
		t.Fatalf("reading latest processed month: %v", err)
	}
	if month != "2026-11" {
		t.Errorf("expected latest processed month 2026-11, got %q", month)
	}

	// A second run finds nothing pending and still converges to success.
	second, err := manager.Trigger(TriggerCron)
	if err != nil {
		t.Fatalf("second trigger failed: %v", err)
	}
	if !manager.Wait(60 * time.Second) {
		t.Fatal("second pipeline run did not finish within 60s")
	}
	if got := manager.Get(second.ID); got == nil || got.Status != RunStatusSuccess {
		t.Fatalf("idempotent re-run should succeed, got %+v", got)
	}
}

// TestPipelineRunFailureIsRecorded forces the crawl to fail (server
// unreachable) and asserts the run converges to failed with the error
// preserved — the state the dashboard must show instead of a silent log
// line.
func TestPipelineRunFailureIsRecorded(t *testing.T) {
	server := fakeReceitaServer(t)
	baseURL := server.URL + "/webdav/"
	server.Close() // nothing to talk to now: every request fails

	tmp := t.TempDir()
	cfg := &config.Config{
		DBDriver:        "sqlite",
		DBFile:          filepath.Join(tmp, "cnpj.sqlite"),
		OutputDir:       filepath.Join(tmp, "zip"),
		ExtractedDir:    filepath.Join(tmp, "extracted"),
		BaseURL:         baseURL,
		DownloadWorkers: 1,
		ImportWorkers:   1,
		AutoCleanup:     true,
	}
	for _, dir := range []string{cfg.OutputDir, cfg.ExtractedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("creating %s: %v", dir, err)
		}
	}

	db, err := database.NewDBDriver(cfg)
	if err != nil {
		t.Fatalf("creating db driver: %v", err)
	}
	if err := db.Connect(); err != nil {
		t.Fatalf("connecting db: %v", err)
	}
	defer db.Close()
	if err := db.InitSchema(); err != nil {
		t.Fatalf("initializing schema: %v", err)
	}

	pipeline := NewPipeline(cfg, db, nil, nil)
	manager := NewRunManager(pipeline.Run)

	accepted, err := manager.Trigger(TriggerManual)
	if err != nil {
		t.Fatalf("trigger failed: %v", err)
	}
	if !manager.Wait(60 * time.Second) {
		t.Fatal("failing pipeline run did not finish within 60s")
	}

	run := manager.Get(accepted.ID)
	if run == nil {
		t.Fatalf("run %s not found after completion", accepted.ID)
	}
	if run.Status != RunStatusFailed {
		t.Fatalf("expected failed, got %q", run.Status)
	}
	if run.Error == "" {
		t.Error("failed run must preserve the error message")
	}
	if run.FinishedAt == nil {
		t.Error("failed run must record its end time")
	}
}
