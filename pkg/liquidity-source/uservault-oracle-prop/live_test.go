package vaultquote

import (
	"context"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
)

// Production smoke test. Requests proofs but never broadcasts a transaction.
func TestRobinhoodFirmQuotes(t *testing.T) {
	if os.Getenv("VAULT_LIVE_QUOTES") != "1" {
		t.Skip("set VAULT_LIVE_QUOTES=1 to use the public API")
	}
	const endpoint = "https://uservault.fun"
	const market = "0x0e1bde0d6dccf4a57dc4cfeb32a67d33c0c1df2a"
	const recipient = "0x000000000000000000000000000000000000beef"
	source := Source{SourceConfig{Endpoint: endpoint, ChainID: 4663}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, _, err := source.GetNewPools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if p.Address != market {
			continue
		}
		tracked, err := source.GetNewPoolState(ctx, p, pool.GetNewPoolStateParams{})
		if err != nil {
			t.Fatal(err)
		}
		sim, err := NewSimulator(pool.FactoryParams{EntityPool: tracked, ChainID: 4663, Opts: pool.FactoryOpts{StaleCheck: true}})
		if err != nil {
			t.Fatal(err)
		}
		client := Client{Endpoint: endpoint}
		for i, amount := range []*big.Int{big.NewInt(1e18), big.NewInt(100000)} {
			input, out := p.Tokens[i].Address, p.Tokens[1-i].Address
			q, err := sim.CalcAmountOut(pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: input, Amount: amount}, TokenOut: out})
			if err != nil || q.TokenAmountOut.Amount.Sign() <= 0 {
				t.Fatalf("indicative quote: %v", err)
			}
			firm, err := client.RFQ(ctx, pool.RFQParams{NetworkID: 4663, PoolID: market, TokenIn: input, TokenOut: out, SwapAmount: amount, RFQRecipient: recipient})
			if err != nil {
				t.Fatal(err)
			}
			if firm.NewAmountOut.Sign() <= 0 || len(firm.Extra.(Leg).AdapterData) == 0 {
				t.Fatal("missing executable quote")
			}
		}
		return
	}
	t.Fatal("ORBIO market missing from discovery")
}
