package msgpack

import (
	"math/big"
	"testing"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/entity"
	vault "github.com/KyberNetwork/kyberswap-dex-lib/pkg/liquidity-source/uservault-oracle-prop"
	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
	"github.com/stretchr/testify/require"
)

func TestUserVaultOracleRoundTrip(t *testing.T) {
	const base = "0x0000000000000000000000000000000000000001"
	const cash = "0x0000000000000000000000000000000000000002"
	const market = "0x0000000000000000000000000000000000000003"
	p := entity.Pool{Address: market, Type: vault.DexType, BlockNumber: 42, Reserves: entity.PoolReserves{"600", "1000"},
		Tokens: []*entity.PoolToken{{Address: base, Swappable: true}, {Address: cash, Swappable: true}},
		Extra:  `{"ChainID":4663,"Market":"` + market + `","Base":"` + base + `","Quote":"` + cash + `","Block":42,"Timestamp":100,"Expires":145,"Rate":["1","1"],"Tiers":[{"Fee":0,"Buy":"1000","Sell":"600"}],"FixedFees":true,"Version":"3"}`}
	sim, err := vault.NewSimulator(pool.FactoryParams{EntityPool: p, ChainID: 4663})
	require.NoError(t, err)
	req := pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: cash, Amount: big.NewInt(400)}, TokenOut: base}
	first, err := sim.CalcAmountOut(req)
	require.NoError(t, err)
	sim.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: first.SwapInfo})
	raw, err := EncodePoolSimulatorsMap(map[string]pool.IPoolSimulator{market: sim})
	require.NoError(t, err)
	restored, err := DecodePoolSimulatorsMap(raw)
	require.NoError(t, err)
	after, err := restored[market].CalcAmountOut(req)
	require.NoError(t, err)
	require.Equal(t, "200", after.TokenAmountOut.Amount.String())
}
