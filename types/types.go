package types

import "github.com/ethereum/go-ethereum/common"

type Chain string

const (
	ETHEREUM Chain = "ethereum"
	AVAX     Chain = "avax"
	ARBITRUM Chain = "arbitrum"
	OPTIMISM Chain = "optimism"
	POLYGON  Chain = "polygon"
	FANTOM   Chain = "fantom"
)

// Main program options, provided as cli arguments
type ApolloOpts struct {
	Realtime   bool
	Db         bool
	Csv        bool
	Stdout     bool
	Interval   int64
	StartBlock int64
	EndBlock   int64
	RateLimit  int
	Chain      string
	LogLevel   int
	LogParts   int
	// WindowSize is the number of blocks fetched per eth_getLogs request in
	// historical event collection. It is also the granularity at which
	// progress can be durably advanced between flushes.
	WindowSize uint64
}

type ResultType int

const (
	Event ResultType = iota
	GlobalEvent
	Method
)

type CallResult struct {
	Err        error
	Chain      Chain
	Type       ResultType
	QueryName  string
	Identifier string
	// EventName can be used to differentiate between events
	// in the final output when recording multiple events
	EventName       string
	ContractAddress common.Address
	BlockNumber     uint64
	BlockHash       common.Hash

	Timestamp uint64
	TxSender  common.Address
	TxIndex   uint
	// LogIndex is the index of the log inside its block. It is used to sort
	// events deterministically, so that re-collecting a block produces the
	// exact same output order as the first run.
	LogIndex uint
	TxHash   common.Hash
	Inputs   map[string]any
	Outputs  map[string]any
}
