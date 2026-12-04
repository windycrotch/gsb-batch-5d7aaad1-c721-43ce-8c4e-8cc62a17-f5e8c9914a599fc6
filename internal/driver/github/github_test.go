package github

import (
	"context"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/bigbadbyte/runbox/internal/ci"
	"github.com/bigbadbyte/runbox/internal/config"
)

func TestRegistered(t *testing.T) {
	d, err := ci.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	if d.Image().Contract != Contract {
		t.Fatalf("contract %q", d.Image().Contract)
	}
}

// The config's driver list and the registry must agree (every listed driver is
// compiled in; nothing registered is unreachable from config).
func TestConfigDriversMatchRegistry(t *testing.T) {
	reg := ci.Names()
	if len(reg) != len(config.Drivers) {
		t.Fatalf("registry %v vs config %v", reg, config.Drivers)
	}
	for i := range reg {
		if reg[i] != config.Drivers[i] {
			t.Fatalf("registry %v vs config %v", reg, config.Drivers)
		}
	}
}

func TestToEvent(t *testing.T) {
	if ev := ToEvent(nil); ev.Demand != -1 || len(ev.Started) != 0 {
		t.Fatalf("nil message: %+v", ev)
	}
	q := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	base := scaleset.JobMessageBase{JobID: "j1", JobDisplayName: "build", OwnerName: "bigbadbyte", RepositoryName: "lib-devops",
		JobWorkflowRef: "bigbadbyte/lib-devops/.github/workflows/ci.yml@refs/heads/main", QueueTime: q, RunnerAssignTime: q.Add(time.Minute), RunnerRequestID: 42}
	msg := &scaleset.RunnerScaleSetMessage{
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base}},
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "r1", JobMessageBase: base}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "r1", Result: "Succeeded", JobMessageBase: base}},
	}
	ev := ToEvent(msg)
	if ev.Demand != 3 || len(ev.Available) != 1 || ev.Available[0].Ref != "42" {
		t.Fatalf("demand/available: %+v", ev)
	}
	s := ev.Started[0]
	if s.Runner != "r1" || s.Job.Owner != "bigbadbyte" || s.Job.Repository != "lib-devops" || s.Job.WorkflowRef != base.JobWorkflowRef ||
		s.Job.Name != "build" || !s.Job.QueuedAt.Equal(q) || s.Job.AssignedAt.Sub(s.Job.QueuedAt) != time.Minute {
		t.Fatalf("started: %+v", s)
	}
	if c := ev.Completed[0]; c.Result != "succeeded" {
		t.Fatalf("result should be lower-cased: %+v", c)
	}
}

// JobAssigned (GitHub assigned a job to this scale set without an offer to
// acquire: the common case on a scale set) is a job of this pool too: the
// scaler needs its identity for an early repo attach (rfc GHA-038).
func TestToEventAssigned(t *testing.T) {
	base := scaleset.JobMessageBase{JobID: "j2", OwnerName: "unusnullus", RepositoryName: "arx-messnenger", WorkflowRunID: 77,
		JobWorkflowRef: "unusnullus/arx-messnenger/.github/workflows/ci.yml@refs/heads/x", RunnerRequestID: 9}
	ev := ToEvent(&scaleset.RunnerScaleSetMessage{JobAssignedMessages: []*scaleset.JobAssigned{{JobMessageBase: base}}})
	if len(ev.Assigned) != 1 || ev.Assigned[0].Job.RunID != "77" || ev.Assigned[0].Job.Repository != "arx-messnenger" ||
		ev.Assigned[0].Job.ID != "j2" || len(ev.Available) != 0 {
		t.Fatalf("assigned: %+v", ev)
	}
}

func TestMissingLabels(t *testing.T) {
	if m := MissingLabels([]string{"self-hosted", "Linux", "X64", "bbb-ci"}, []string{"bbb-ci", "self-hosted", "linux", "x64"}); len(m) != 0 {
		t.Fatalf("case-insensitive match failed: %v", m)
	}
	if m := MissingLabels([]string{"bbb-ci"}, []string{"bbb-ci", "self-hosted"}); len(m) != 1 || m[0] != "self-hosted" {
		t.Fatalf("missing: %v", m)
	}
}

type capHandler struct {
	n      int
	events int
}

func (h *capHandler) HandleEvent(context.Context, ci.Event) error { h.events++; return nil }
func (h *capHandler) Capacity() int                               { return h.n }

type plainHandler struct{ events int }

func (h *plainHandler) HandleEvent(context.Context, ci.Event) error { h.events++; return nil }

type fakeCap struct{ set []int }

func (f *fakeCap) SetMaxRunners(n int) { f.set = append(f.set, n) }

// After every event the advertised capacity goes to the listener, which sends
// it on its next poll (rfc GHA-041); handlers that don't advertise leave it
// alone (maxRunners from the session's start).
func TestAdapterAdvertisesCapacity(t *testing.T) {
	ctx := context.Background()
	h, c := &capHandler{n: 3}, &fakeCap{}
	a := adapter{h: h, cap: c}
	if err := a.Scale(ctx, nil); err != nil { // a poll timeout counts too
		t.Fatal(err)
	}
	h.n = 1
	_ = a.Scale(ctx, &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}})
	if h.events != 2 || len(c.set) != 2 || c.set[0] != 3 || c.set[1] != 1 {
		t.Fatalf("events %d, capacities %v: want 2 events, [3 1]", h.events, c.set)
	}
	p, c2 := &plainHandler{}, &fakeCap{}
	_ = adapter{h: p, cap: c2}.Scale(ctx, nil)
	if p.events != 1 || len(c2.set) != 0 {
		t.Fatalf("no advertiser: capacity untouched, got %v", c2.set)
	}
}
