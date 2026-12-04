package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/node"
)

// A busy local API port gives way to a free one when the port was not asked
// for, and fails when it was.
func TestABusyLocalPortGivesWay(t *testing.T) {
	t.Setenv("IMECE_OFFLINE", "1")
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, ps, _ := net.SplitHostPort(busy.Addr().String())
	port, _ := strconv.Atoi(ps)

	dir := filepath.Join(t.TempDir(), "n")
	if _, err := node.Init(dir, node.Setup{Name: "solo"}); err != nil {
		t.Fatal(err)
	}
	if err := runNode(context.Background(), dir, port, false, &bytes.Buffer{}, nil); err == nil {
		t.Fatal("an asked-for busy port must fail")
	}

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runNode(ctx, dir, port, true, &bytes.Buffer{}, func(http.Handler) { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the node did not start: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the node did not start in time")
	}
	info, err := localapi.ReadInfo(filepath.Join(dir, localapi.FileName))
	if err != nil || info.Addr == busy.Addr().String() {
		t.Fatalf("local.json: %+v %v", info, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
