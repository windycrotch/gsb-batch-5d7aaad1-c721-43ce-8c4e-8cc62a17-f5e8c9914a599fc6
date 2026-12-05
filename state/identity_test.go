package state

import (
	"strings"
	"testing"
)

func TestQueryIdentityStable(t *testing.T) {
	specs := []EventSpec{
		{Event: "Swap", Address: "0xabc", Outputs: []string{"amount0In", "amount1In"}},
	}

	first := QueryIdentity("q", "ethereum", 100, 200, specs)
	second := QueryIdentity("q", "ethereum", 100, 200, specs)

	if first != second {
		t.Fatalf("identity not stable: %q vs %q", first, second)
	}

	if !strings.HasPrefix(first, "q-") {
		t.Fatalf("identity should be prefixed with the query name, got %q", first)
	}
}

func TestQueryIdentityOrderIndependent(t *testing.T) {
	specsA := []EventSpec{
		{Event: "Swap", Address: "0xabc", Outputs: []string{"a", "b"}},
		{Event: "Mint", Address: "0xdef", Outputs: []string{"c"}},
	}
	specsB := []EventSpec{
		{Event: "Mint", Address: "0xdef", Outputs: []string{"c"}},
		{Event: "Swap", Address: "0xabc", Outputs: []string{"b", "a"}},
	}

	if QueryIdentity("q", "ethereum", 1, 2, specsA) != QueryIdentity("q", "ethereum", 1, 2, specsB) {
		t.Fatal("identity must not depend on event or output declaration order")
	}
}

func TestQueryIdentityChangesWithDefinition(t *testing.T) {
	base := []EventSpec{{Event: "Swap", Address: "0xabc", Outputs: []string{"a"}}}

	cases := []struct {
		name  string
		qName string
		chain string
		start uint64
		end   uint64
		specs []EventSpec
	}{
		{"different query name", "other", "ethereum", 1, 2, base},
		{"different chain", "q", "polygon", 1, 2, base},
		{"different start", "q", "ethereum", 9, 2, base},
		{"different end", "q", "ethereum", 1, 3, base},
		{"different event", "q", "ethereum", 1, 2, []EventSpec{{Event: "Transfer", Address: "0xabc", Outputs: []string{"a"}}}},
		{"different address", "q", "ethereum", 1, 2, []EventSpec{{Event: "Swap", Address: "0xdef", Outputs: []string{"a"}}}},
		{"different outputs", "q", "ethereum", 1, 2, []EventSpec{{Event: "Swap", Address: "0xabc", Outputs: []string{"b"}}}},
	}

	reference := QueryIdentity("q", "ethereum", 1, 2, base)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if QueryIdentity(tc.qName, tc.chain, tc.start, tc.end, tc.specs) == reference {
				t.Fatalf("identity should change when %s", tc.name)
			}
		})
	}
}
