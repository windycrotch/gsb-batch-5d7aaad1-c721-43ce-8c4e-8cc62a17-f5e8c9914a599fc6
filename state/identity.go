package state

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// QueryIdentity builds a stable, collision-resistant key for a query's progress.
//
// The key includes every piece of schema information that determines which
// events are collected and how they are interpreted. If the schema changes in
// any relevant way (contracts, events, outputs, chain or range), the key changes
// too and collection restarts from the new range instead of silently resuming
// progress that belongs to a different query definition.
//
// name is included explicitly so two identical definitions with different query
// names still get independent progress entries.
func QueryIdentity(name, chain string, startBlock, endBlock uint64, specs []EventSpec) string {
	var b strings.Builder

	fmt.Fprintf(&b, "name=%s\n", name)
	fmt.Fprintf(&b, "chain=%s\n", chain)
	fmt.Fprintf(&b, "start=%d\n", startBlock)
	fmt.Fprintf(&b, "end=%d\n", endBlock)

	// EventSpecs are normalized through sorting so map iteration order (or
	// declaration order differences that don't change semantics) can't produce
	// different keys for the same query.
	normalized := make([]EventSpec, len(specs))
	copy(normalized, specs)
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].Address != normalized[j].Address {
			return normalized[i].Address < normalized[j].Address
		}
		if normalized[i].Event != normalized[j].Event {
			return normalized[i].Event < normalized[j].Event
		}
		return strings.Join(normalized[i].Outputs, ",") < strings.Join(normalized[j].Outputs, ",")
	})

	for _, spec := range normalized {
		outputs := append([]string(nil), spec.Outputs...)
		sort.Strings(outputs)
		fmt.Fprintf(&b, "event=%s address=%s outputs=%s\n", spec.Event, spec.Address, strings.Join(outputs, ","))
	}

	sum := sha256.Sum256([]byte(b.String()))
	return name + "-" + hex.EncodeToString(sum[:16])
}

// EventSpec is the identity-relevant description of a single event in a query.
type EventSpec struct {
	// Event is the event name (e.g. "Transfer").
	Event string
	// Address is the contract address emitting the event. It is empty for
	// global (chain-wide) events.
	Address string
	// Outputs are the event fields the query records.
	Outputs []string
}
