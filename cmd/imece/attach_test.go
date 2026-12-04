package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAttach replaces what attachApp reaches outside: the launcher, the
// service and the browser. The launcher answers once up is set.
func fakeAttach(t *testing.T, svc *appService) (up *atomic.Bool, opened *atomic.Value) {
	t.Helper()
	up, opened = &atomic.Bool{}, &atomic.Value{}
	oldRunning, oldFind, oldOpen := launcherRunning, findService, openURL
	oldGrace, oldWait := attachGrace, attachWait
	t.Cleanup(func() {
		launcherRunning, findService, openURL = oldRunning, oldFind, oldOpen
		attachGrace, attachWait = oldGrace, oldWait
	})
	attachGrace, attachWait = 300*time.Millisecond, 2*time.Second
	launcherRunning = func(string) (string, bool) {
		if up.Load() {
			return "http://127.0.0.1:1/?token=t", true
		}
		return "", false
	}
	findService = func() (appService, bool) {
		if svc == nil {
			return appService{}, false
		}
		return *svc, true
	}
	openURL = func(url string) error { opened.Store(url); return nil }
	return up, opened
}

func attach(t *testing.T) (error, string, time.Duration) {
	t.Helper()
	var out, errb bytes.Buffer
	start := time.Now()
	err := attachApp(context.Background(), env{stdout: &out, stderr: &errb}, t.TempDir())
	return err, out.String() + errb.String(), time.Since(start)
}

// With no launcher and no service, --attach stops after the short grace time
// and says how to start imece, instead of waiting the long time.
func TestAttachWithNoServiceStopsSoon(t *testing.T) {
	fakeAttach(t, nil)
	err, _, took := attach(t)
	if err == nil || !strings.Contains(err.Error(), "imece app") {
		t.Fatalf("err = %v, want one that says to run imece app", err)
	}
	if took > time.Second {
		t.Fatalf("took %s; it must not wait for a service that is not there", took)
	}
}

// With no launcher, --attach starts the service and opens its page.
func TestAttachStartsTheService(t *testing.T) {
	var up *atomic.Bool
	started := 0
	svc := &appService{name: "test", start: func() error {
		started++
		go func() { time.Sleep(200 * time.Millisecond); up.Store(true) }()
		return nil
	}}
	up, opened := fakeAttach(t, svc)
	err, out, _ := attach(t)
	if err != nil {
		t.Fatal(err)
	}
	if started != 1 || opened.Load() == nil || !strings.Contains(out, "starting the service") {
		t.Fatalf("started %d, opened %v, out %q", started, opened.Load(), out)
	}
}

// A launcher that answers in the grace time is opened, and the service is
// left alone.
func TestAttachOpensARunningLauncher(t *testing.T) {
	svc := &appService{name: "test", start: func() error { t.Error("the service must not start"); return nil }}
	up, opened := fakeAttach(t, svc)
	up.Store(true)
	if err, _, _ := attach(t); err != nil || opened.Load() == nil {
		t.Fatalf("err %v, opened %v", err, opened.Load())
	}
}

// A service that does not start, or starts and opens no page, is an error.
func TestAttachWithAServiceThatFails(t *testing.T) {
	fakeAttach(t, &appService{name: "test", start: func() error { return errors.New("no") }})
	if err, _, _ := attach(t); err == nil || !strings.Contains(err.Error(), "could not start") {
		t.Fatalf("err = %v", err)
	}
	fakeAttach(t, &appService{name: "test", start: func() error { return nil }})
	if err, _, _ := attach(t); err == nil || !strings.Contains(err.Error(), "did not open its page") {
		t.Fatalf("err = %v", err)
	}
}
