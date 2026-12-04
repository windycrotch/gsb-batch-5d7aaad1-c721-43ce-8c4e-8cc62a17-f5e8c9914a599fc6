package localapi_test

import (
	"context"
	"testing"

	"imece/internal/localapi"
	"imece/internal/testnet"
)

// Clearing hides the events from the dashboard but keeps the log, and the
// IDs of later events go on above the cleared one.
func TestClearEventsKeepsTheLogAndLaterIDsGoOn(t *testing.T) {
	nw := testnet.New(t)
	c := nw.Founder.Client
	ctx := context.Background()
	if _, err := c.Post(ctx, localapi.NewTask{TaskSpec: specOf("before", "")}); err != nil {
		t.Fatal(err)
	}
	before, err := c.Events(ctx, 0, 1000)
	if err != nil || len(before) == 0 {
		t.Fatalf("events: %v %v", before, err)
	}
	through, err := c.ClearEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if through != before[len(before)-1].ID {
		t.Fatalf("cleared through %d, want %d", through, before[len(before)-1].ID)
	}
	st, err := c.Status(ctx)
	if err != nil || st.EventsCleared != through {
		t.Fatalf("status: %+v %v", st, err)
	}
	if kept, _ := c.Events(ctx, 0, 1000); len(kept) < len(before) {
		t.Fatalf("the log lost events: %d of %d", len(kept), len(before))
	}
	if _, err := c.Post(ctx, localapi.NewTask{TaskSpec: specOf("after", "")}); err != nil {
		t.Fatal(err)
	}
	later, err := c.Events(ctx, through, 1000)
	if err != nil || len(later) == 0 || later[0].ID <= through {
		t.Fatalf("events after the clear: %v %v", later, err)
	}
}
