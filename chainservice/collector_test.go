package chainservice

import (
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// erc20TransferEvent builds the ABI description of
// `Transfer(address indexed from, address indexed to, uint256 value)` without
// needing an external ABI JSON file.
func erc20TransferEvent(t *testing.T) abi.Event {
	t.Helper()

	addressType, err := abi.NewType("address", "", nil)
	if err != nil {
		t.Fatalf("address type: %v", err)
	}

	uint256Type, err := abi.NewType("uint256", "", nil)
	if err != nil {
		t.Fatalf("uint256 type: %v", err)
	}

	return abi.Event{
		Name: "Transfer",
		Inputs: abi.Arguments{
			{Name: "from", Type: addressType, Indexed: true},
			{Name: "to", Type: addressType, Indexed: true},
			{Name: "value", Type: uint256Type, Indexed: false},
		},
	}
}

func TestEventMetaKeyUniqueness(t *testing.T) {
	logs := []types.Log{
		{BlockNumber: 9, TxHash: common.HexToHash("0x01"), TxIndex: 0, Index: 0, Address: common.HexToAddress("0xAA")},
		{BlockNumber: 9, TxHash: common.HexToHash("0x01"), TxIndex: 0, Index: 1, Address: common.HexToAddress("0xAA")},
		{BlockNumber: 9, TxHash: common.HexToHash("0x02"), TxIndex: 1, Index: 0, Address: common.HexToAddress("0xAA")},
		// Same log index as another entry but a different transaction/block:
		// still a distinct log.
		{BlockNumber: 10, TxHash: common.HexToHash("0x03"), TxIndex: 0, Index: 0, Address: common.HexToAddress("0xAA")},
		// Same (block, transaction, index) but emitted by another contract: the
		// address makes this a distinct event.
		{BlockNumber: 9, TxHash: common.HexToHash("0x01"), TxIndex: 0, Index: 0, Address: common.HexToAddress("0xBB")},
	}

	seen := make(map[eventMetaKey]bool)
	for _, l := range logs {
		key := eventMetaKeyOf(l)
		if seen[key] {
			t.Fatalf("duplicate event meta key for block=%d tx=%d index=%d addr=%s",
				l.BlockNumber, l.TxIndex, l.Index, l.Address.Hex())
		}

		seen[key] = true
	}
}

func TestSortLogsIsDeterministic(t *testing.T) {
	// Deliberately shuffled input, including several logs in the same block
	// and transaction.
	logs := []types.Log{
		{BlockNumber: 12, TxIndex: 2, Index: 0},
		{BlockNumber: 10, TxIndex: 1, Index: 0},
		{BlockNumber: 12, TxIndex: 0, Index: 1},
		{BlockNumber: 10, TxIndex: 1, Index: 1},
		{BlockNumber: 12, TxIndex: 0, Index: 0},
		{BlockNumber: 10, TxIndex: 0, Index: 0},
	}

	sortLogs(logs)

	want := []struct{ block, tx, index uint64 }{
		{10, 0, 0},
		{10, 1, 0},
		{10, 1, 1},
		{12, 0, 0},
		{12, 0, 1},
		{12, 2, 0},
	}

	if len(logs) != len(want) {
		t.Fatalf("got %d logs, want %d", len(logs), len(want))
	}

	for i, w := range want {
		got := logs[i]
		if uint64(got.BlockNumber) != w.block || uint64(got.TxIndex) != w.tx || uint64(got.Index) != w.index {
			t.Fatalf("position %d: got (block=%d tx=%d index=%d), want (block=%d tx=%d index=%d)",
				i, got.BlockNumber, got.TxIndex, got.Index, w.block, w.tx, w.index)
		}
	}
}

func TestSortLogsStableAcrossRepeatedSorts(t *testing.T) {
	logs := []types.Log{
		{BlockNumber: 5, TxIndex: 3, Index: 1},
		{BlockNumber: 5, TxIndex: 1, Index: 0},
		{BlockNumber: 5, TxIndex: 3, Index: 0},
	}

	sortLogs(logs)
	first := make([]eventMetaKey, len(logs))
	for i, l := range logs {
		first[i] = eventMetaKeyOf(l)
	}

	// Re-sorting an already sorted slice must not change the order.
	sortLogs(logs)
	for i, l := range logs {
		if eventMetaKeyOf(l) != first[i] {
			t.Fatalf("re-sorting changed order at position %d", i)
		}
	}
}

func TestBuildIndexedEvents(t *testing.T) {
	// ERC20 Transfer(address indexed from, address indexed to, uint256 value):
	// topic positions are from=1, to=2.
	event := erc20TransferEvent(t)

	indexed := buildIndexedEvents(event, []string{"from", "to", "value"})

	if indexed["from"] != 1 {
		t.Fatalf("from topic position = %d, want 1", indexed["from"])
	}

	if indexed["to"] != 2 {
		t.Fatalf("to topic position = %d, want 2", indexed["to"])
	}

	if _, ok := indexed["value"]; ok {
		t.Fatal("non-indexed output must not appear in the indexed map")
	}
}

func TestSplitBlockRangeCoversEveryBlockOnce(t *testing.T) {
	cases := []struct {
		name       string
		from, to   int64
		parts      int64
		wantRanges int
	}{
		{"single block", 10, 10, 5, 1},
		{"exact division", 1, 10, 5, 5}, // 10 numbers / 5 -> 2 per range
		{"remainder", 1, 10, 3, 3},      // chunks of 4,4,2
		{"more parts than blocks", 1, 3, 50, 3},
		{"large range", 1000, 1999, 50, 50},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ranges := splitBlockRange(tc.from, tc.to, tc.parts)

			if len(ranges) != tc.wantRanges {
				t.Fatalf("got %d ranges, want %d: %+v", len(ranges), tc.wantRanges, ranges)
			}

			// First range starts at `from`, last ends at `to`.
			if ranges[0].from != tc.from {
				t.Fatalf("first range starts at %d, want %d", ranges[0].from, tc.from)
			}

			if ranges[len(ranges)-1].to != tc.to {
				t.Fatalf("last range ends at %d, want %d", ranges[len(ranges)-1].to, tc.to)
			}

			// No gaps and no overlaps: each range starts exactly one block after
			// the previous one ends.
			covered := 0
			for i, r := range ranges {
				if r.to < r.from {
					t.Fatalf("range %d is inverted: %+v", i, r)
				}

				covered += int(r.to - r.from + 1)

				if i > 0 && r.from != ranges[i-1].to+1 {
					t.Fatalf("gap/overlap between %+v and %+v", ranges[i-1], r)
				}
			}

			wantCount := int(tc.to - tc.from + 1)
			if covered != wantCount {
				t.Fatalf("covered %d blocks, want %d", covered, wantCount)
			}
		})
	}
}

func TestSplitBlockRangeInvalidInput(t *testing.T) {
	if got := splitBlockRange(10, 5, 3); got != nil {
		t.Fatalf("inverted range should return nil, got %+v", got)
	}

	if got := splitBlockRange(1, 10, 0); got != nil {
		t.Fatalf("zero parts should return nil, got %+v", got)
	}
}
