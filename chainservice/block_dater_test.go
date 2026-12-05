package chainservice

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/ethclient"
)

// TestBlockByTime requires a live Arbitrum websocket endpoint. It is skipped by
// default so the package test suite stays hermetic; opt in with
// APOLLO_RUN_NETWORK_TESTS=1.
func TestBlockByTime(t *testing.T) {
	if os.Getenv("APOLLO_RUN_NETWORK_TESTS") == "" {
		t.Skip("skipping network test; set APOLLO_RUN_NETWORK_TESTS=1 to run")
	}

	rpcUrl := "wss://arb-mainnet.g.alchemy.com/v2/4pRMjCWK8ZXbg0rqCBYT9surz2k26oH5"
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()

	client, err := ethclient.DialContext(ctx, rpcUrl)
	if err != nil {
		t.Fatal(err)
	}

	dater := NewBlockDater(client)

	target, err := dater.BlockNumberByTimestamp(ctx, 1653083262)
	if err != nil {
		t.Fatal(err)
	}

	// should be around 10767286
	fmt.Println("final target: ", target)
}
