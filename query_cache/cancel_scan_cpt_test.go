package query_cache

import (
	"context"
	"testing"
	"time"
)

// These tests cover the active scan-cancellation hook added for the Execute
// cancellation chain: the scan owner registers a cancel func on the set request
// (via CacheRequest.ScanCancel or QueryCache.SetScanCancel). When the scan's last
// subscriber leaves because its caller cancelled, the hook fires immediately so
// the scan's fetch and row-building context is cancelled without waiting for the
// next row write to discover there are no readers. A query arriving afterwards
// must not join the abandoned scan: it starts a scan of its own.

// TestCPTQueryCache_ScanCancelFieldFiresWhenLastSubscriberLeaves wires the cancel
// through CacheRequest.ScanCancel (the path the plugin uses).
func TestCPTQueryCache_ScanCancelFieldFiresWhenLastSubscriberLeaves(t *testing.T) {
	c := newTestQueryCache(t, 64, time.Hour)
	ownCtx, closeOwn := context.WithCancel(context.Background())
	defer closeOwn()
	own := newTestReader(0)

	req := newQueryRequest("cpt-field-scan", 3600)
	req.StreamContext = ownCtx
	scanCtx, cancelScan := context.WithCancel(context.Background())
	defer cancelScan()
	req.ScanCancel = cancelScan

	if err := c.Get(context.Background(), req, own.stream, own.stream); !IsCacheMiss(err) {
		t.Fatalf("Get returned %v, want a cache miss that starts a scan", err)
	}
	scan := &testScan{t: t, c: c, callId: "cpt-field-scan", rowBytes: 100}
	if err := scan.write(5); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the scan owner is subscribed", func() bool { return scan.readers() == 1 })

	// the owner's caller disconnects: the owner's subscriber is the last reader
	closeOwn()

	waitUntil(t, "the registered scan context to be cancelled", func() bool { return scanCtx.Err() != nil })
	waitUntil(t, "the scan has no subscribers", func() bool { return scan.readers() == 0 })

	// the abandoned scan is marked failed; a new identical query must miss and
	// start its own scan rather than wait on the cancelled one
	late := newTestReader(0)
	lateDone := startQuery(c, "cpt-field-late", 3600, late)
	select {
	case err := <-lateDone:
		if !IsCacheMiss(err) {
			t.Fatalf("late query returned %v, want a cache miss that starts a new scan", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the late query joined the scan that lost its last subscriber and waits for rows it will never get")
	}

	// clean up the abandoned first scan, then finish the late scan normally
	c.AbortSet(context.Background(), "cpt-field-scan", context.Canceled)

	lateScan := &testScan{t: t, c: c, callId: "cpt-field-late", rowBytes: 100}
	if err := lateScan.write(2 * rowBufferSize); err != nil {
		t.Fatalf("late scan write: %v", err)
	}
	if err := waitFor(t, "EndSet late", lateScan.end()); err != nil {
		t.Fatalf("EndSet late: %v", err)
	}
	late.checkRows(t, "late query", "cpt-field-late", lateScan.rows)
	checkNoPins(t, c)
}

// TestCPTQueryCache_SetScanCancelAfterScanEndsCancelsImmediately covers the
// registration race where the scan has already completed and been removed from
// the set-request map before the owner registers its cancel: the cancel is
// invoked at once instead of the owner's pipeline outliving a finished scan.
func TestCPTQueryCache_SetScanCancelAfterScanEndsCancelsImmediately(t *testing.T) {
	c := newTestQueryCache(t, 64, time.Hour)
	scan := startTestScan(t, c, "cpt-done-scan", 3600, 100, newTestReader(0))
	if err := scan.write(rowBufferSize + 2); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, "EndSet", scan.end()); err != nil {
		t.Fatalf("EndSet: %v", err)
	}

	called := make(chan struct{}, 1)
	scanCtx, cancelScan := context.WithCancel(context.Background())
	defer cancelScan()
	c.SetScanCancel("cpt-done-scan", func() {
		cancelScan()
		select {
		case called <- struct{}{}:
		default:
		}
	})
	select {
	case <-called:
	case <-time.After(testWait):
		t.Fatal("SetScanCancel did not cancel immediately for a scan that already ended")
	}
	if scanCtx.Err() == nil {
		t.Fatal("the registered context was not cancelled")
	}
	checkNoPins(t, c)
}

// TestCPTQueryCache_SetScanCancelFiresOnAbort verifies AbortSet invokes the
// registered cancel even when the scan is still registered, so a blocked pull
// is released by an explicit abort as well as by the last-subscriber path.
func TestCPTQueryCache_SetScanCancelFiresOnAbort(t *testing.T) {
	c := newTestQueryCache(t, 64, time.Hour)
	scan := startTestScan(t, c, "cpt-abort-scan", 3600, 100, newTestReader(0))
	if err := scan.write(3); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the scan owner is subscribed", func() bool { return scan.readers() == 1 })

	called := make(chan struct{}, 1)
	scanCtx, cancelScan := context.WithCancel(context.Background())
	defer cancelScan()
	c.SetScanCancel("cpt-abort-scan", func() {
		cancelScan()
		select {
		case called <- struct{}{}:
		default:
		}
	})

	c.AbortSet(context.Background(), "cpt-abort-scan", context.Canceled)
	select {
	case <-called:
	case <-time.After(testWait):
		t.Fatal("AbortSet did not invoke the registered scan cancel")
	}
	if scanCtx.Err() == nil {
		t.Fatal("the abort did not cancel the scan context")
	}
	checkNoPins(t, c)
}
