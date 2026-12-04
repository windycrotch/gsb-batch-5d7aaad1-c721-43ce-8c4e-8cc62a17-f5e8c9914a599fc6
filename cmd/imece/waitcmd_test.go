package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"imece/internal/localapi"
	"imece/internal/queue"
	"imece/internal/testnet"
)

func TestNewsSince(t *testing.T) {
	tasks := []queue.Task{
		{Status: queue.Submitted, UpdatedAt: 100},
		{Status: queue.Submitted, UpdatedAt: 99},
		{Status: queue.Blocked, UpdatedAt: 101},
		{Status: queue.Open, UpdatedAt: 200},                                                 // a reject or a new post: no news
		{Status: queue.Open, UpdatedAt: 200, Releases: []queue.Release{{At: 90}, {At: 100}}}, // the last release counts
		{Status: queue.Open, UpdatedAt: 200, Releases: []queue.Release{{At: 99}}},
		{Status: queue.Running, UpdatedAt: 300},
	}
	tasks[0].ID, tasks[1].ID, tasks[2].ID, tasks[3].ID, tasks[4].ID, tasks[5].ID, tasks[6].ID = "s", "old", "b", "o", "r", "oldr", "run"
	stale := []queue.StaleResult{{ID: 1, TaskID: "x", At: 99}, {ID: 2, TaskID: "y", At: 100}}
	var got []string
	for _, n := range newsSince(tasks, stale, 100) {
		got = append(got, n.Task+":"+n.Kind)
	}
	if strings.Join(got, " ") != "s:submitted b:blocked r:released y:stale" {
		t.Fatalf("news: %v", got)
	}
}

// imece wait ends for a release, which a loop over the statuses does not
// see: the card is open again.
func TestWaitEndsForARelease(t *testing.T) {
	nw := testnet.New(t)
	w := nw.Join("worker", nw.Founder)
	od := "--dir=" + nw.Founder.Dir
	ctx := context.Background()

	if code, out, msg := exec(t, "wait", od); code != 0 || !strings.Contains(out, "nothing more can come") {
		t.Fatalf("wait with nothing out: %d %q %s", code, out, msg)
	}
	task, err := nw.Founder.Client.Post(ctx, localapi.NewTask{Title: "build for the web", Body: "needs the WebGL module"})
	if err != nil {
		t.Fatal(err)
	}
	if code, out, _ := exec(t, "wait", od, "--timeout", "100ms"); code != 0 || !strings.Contains(out, "Nothing new") || !strings.Contains(out, "--since ") {
		t.Fatalf("wait that runs out: %d %q", code, out)
	}

	type ended struct {
		code     int
		out, msg string
		after    time.Duration
	}
	done := make(chan ended, 1)
	since := time.Now().Unix()
	go func() {
		began := time.Now()
		code, out, msg := exec(t, "wait", od, "--since", strconv.FormatInt(since, 10), "--json")
		done <- ended{code, out, msg, time.Since(began)}
	}()
	time.Sleep(500 * time.Millisecond)
	job, err := w.Client.Next(ctx, nil, 5)
	if err != nil || job == nil || job.Grant.Task.ID != task.ID {
		t.Fatalf("next: %+v %v", job, err)
	}
	if err := w.Client.Release(ctx, nw.Founder.Key(), task.ID, "this machine has no WebGL module"); err != nil {
		t.Fatal(err)
	}
	var e ended
	select {
	case e = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("imece wait did not end for the release")
	}
	var res waitResult
	if err := json.Unmarshal([]byte(e.out), &res); e.code != 0 || err != nil {
		t.Fatalf("wait: %d %q %s %v", e.code, e.out, e.msg, err)
	}
	if len(res.News) != 1 || res.News[0].Task != task.ID || res.News[0].Kind != "released" || res.News[0].Reason != "this machine has no WebGL module" {
		t.Fatalf("news: %+v", res)
	}
	if e.after < 400*time.Millisecond {
		t.Fatalf("wait ended after %v, before the release", e.after)
	}
}
