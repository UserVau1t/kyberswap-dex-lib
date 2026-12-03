package vaultquote

import "github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"

// DexLib discovers this concrete type when generating its simulator wire registry.
type PoolSimulator struct {
	pool.Pool
	state      snapshot
	book       *remainingInventory
	staleCheck bool
}

type Simulator = PoolSimulator
