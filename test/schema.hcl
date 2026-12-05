start_block = 10000000
end_block = 10000500
block_interval = 100

// Query with a contract method: used by the method caller tests.
query token_metadata {
  chain = "ethereum"

  contract {
    address = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
    abi = "erc20.abi.json"

    method name {
      outputs = [""]
    }
  }

  save {
    block = blocknumber
    name = name
  }
}

// Query with a contract event: used by the event filter tests.
query pair_swaps {
  chain = "arbitrum"

  contract {
    address = "0x905dfCD5649217c42684f23958568e533C711Aa3"
    abi = "unipair.abi.json"

    event Swap {
      outputs = ["amount0In", "amount1In", "amount0Out", "amount1Out"]
    }
  }

  save {
    block = blocknumber
    tx_hash = tx_hash
    amount0_in = amount0In
    amount1_in = amount1In
    amount0_out = amount0Out
    amount1_out = amount1Out
  }
}
