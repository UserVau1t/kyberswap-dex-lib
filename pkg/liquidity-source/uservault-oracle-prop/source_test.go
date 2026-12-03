package vaultquote

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/entity"
	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
	"github.com/holiman/uint256"
)

func trackedPool(t *testing.T) pool.IPoolSimulator {
	return trackedTiers(t, true, []map[string]any{{"fee": 0, "buy": "1000", "sell": "600"}})
}
func trackedTiers(t *testing.T, fixed bool, tiers []map[string]any) pool.IPoolSimulator {
	t.Helper()
	const market = "0x0000000000000000000000000000000000000002"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/aggregator/pools":
			json.NewEncoder(w).Encode(map[string]any{"chainId": 31337, "pools": []pair{{market, base, cash, 18, 6}}})
		case "/api/v1/aggregator/state":
			if r.URL.Query().Get("market") != market {
				t.Error("unbound market")
			}
			json.NewEncoder(w).Encode(map[string]any{"chainId": 31337, "market": market, "base": base, "quote": cash, "block": 99,
				"hash": "0x0100000000000000000000000000000000000000000000000000000000000000", "version": "3",
				"timestamp": time.Now().Unix(), "expires": time.Now().Unix() + 180, "rate": []string{"1", "1"},
				"fixedFees": fixed, "tiers": tiers})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := Source{SourceConfig{server.URL, 31337}}
	ctx := context.Background()
	entries, cursor, err := s.GetNewPools(ctx, nil)
	if err != nil || len(entries) != 1 || len(entries[0].Reserves) != 2 || entries[0].Reserves[0] != "0" || entries[0].Reserves[1] != "0" {
		t.Fatalf("discovery: %v", err)
	}
	next, _, err := s.GetNewPools(ctx, cursor)
	if err != nil || len(next) != 0 {
		t.Fatalf("repeat discovery: %v", err)
	}
	tracked, err := s.GetNewPoolState(ctx, entries[0], pool.GetNewPoolStateParams{})
	if err != nil {
		t.Fatal(err)
	}
	sim, err := pool.Factory(DexType)(pool.FactoryParams{EntityPool: tracked, ChainID: 31337, Opts: pool.FactoryOpts{StaleCheck: true}})
	if err != nil {
		t.Fatal(err)
	}
	return sim
}
func TestSearchChoosesByOutput(t *testing.T) {
	ctx := context.Background()
	sim := trackedPool(t)
	for _, tc := range []struct {
		name      string
		quote     func(int64) int64
		wantVault int64
	}{
		{"external better", func(n int64) int64 { return 2 * n }, 0},
		{"inventory boundary", func(n int64) int64 { return n / 2 }, 600},
		{"interior optimum", func(n int64) int64 {
			if n <= 700 {
				return 2 * n
			}
			return 1400 + (n-700)/2
		}, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, err := Search(ctx, sim, cash, base, big.NewInt(1000), func(_ context.Context, n *big.Int) (*big.Int, error) { return big.NewInt(tc.quote(n.Int64())), nil })
			if err != nil || route.VaultIn.Int64() != tc.wantVault || route.ExternalIn.Int64() != 1000-tc.wantVault {
				t.Fatalf("selection: %+v %v", route, err)
			}
		})
	}
	fail := func(_ context.Context, _ *big.Int) (*big.Int, error) {
		return nil, errors.New("external pool unavailable")
	}
	if _, err := Search(ctx, sim, cash, base, big.NewInt(1000), fail); err == nil {
		t.Fatal("returned an incomplete swap")
	}
	route, err := Search(ctx, sim, cash, base, big.NewInt(400), fail)
	if err != nil || route.VaultIn.Int64() != 400 {
		t.Fatalf("Vault can fill alone: %v", err)
	}
}
func TestCloneExhaustsOnlyAllocatedSide(t *testing.T) {
	s := trackedPool(t)
	clone := s.CloneState()
	q, err := clone.CalcAmountOut(pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: base, Amount: big.NewInt(1400)}, TokenOut: cash})
	if err != nil || q.RemainingTokenAmountIn.Amount.Int64() != 400 || q.TokenAmountOut.Amount.Int64() != 1000 {
		t.Fatal("sell-side capacity", err)
	}
	clone.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: q.SwapInfo})
	if len(clone.CanSwapTo(base)) != 0 || len(clone.CanSwapTo(cash)) != 1 || len(s.CanSwapTo(base)) != 1 {
		t.Fatal("reused consumed inventory or mutated original")
	}
}

func TestRemainingInventoryByTier(t *testing.T) {
	rows := []map[string]any{{"fee": 100, "buy": "100", "sell": "100"}, {"fee": 300, "buy": "300", "sell": "300"}}
	for _, tc := range []struct {
		name, input, output                string
		firstIn, firstOut, nextIn, nextOut int64
		index                              int
	}{
		{"buy", cash, base, 204, 200, 103, 100, 0},
		{"sell", base, cash, 200, 196, 100, 97, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := trackedTiers(t, true, rows)
			branch := root.CloneState()
			quote := func(s pool.IPoolSimulator, amount int64) *pool.CalcAmountOutResult {
				t.Helper()
				q, err := s.CalcAmountOut(pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: tc.input, Amount: big.NewInt(amount)}, TokenOut: tc.output})
				if err != nil {
					t.Fatal(err)
				}
				return q
			}
			first := quote(branch, tc.firstIn)
			if first.TokenAmountOut.Amount.Int64() != tc.firstOut {
				t.Fatal("first amount", first.TokenAmountOut)
			}
			update := pool.UpdateBalanceParams{SwapInfo: first.SwapInfo}
			branch.UpdateBalance(update)
			branch.UpdateBalance(update)
			if branch.GetReserves()[tc.index].Int64() != 200 || root.GetReserves()[tc.index].Int64() != 400 {
				t.Fatal("double debit or shared clone")
			}
			if branch.GetReserves()[1-tc.index].Int64() != 400 {
				t.Fatal("counted a hypothetical input as firm liquidity")
			}
			second := quote(branch, tc.nextIn)
			if second.TokenAmountOut.Amount.Int64() != tc.nextOut {
				t.Fatal("wrong remaining fee tier", second.TokenAmountOut)
			}
			if second.SwapInfo.(quotedAllocation).MarginalOut != second.TokenAmountOut.Amount.String() {
				t.Fatal("RFQ lost its projected exact output")
			}
			sibling := branch.CloneState()
			sibling.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: second.SwapInfo})
			branch.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: quote(root, tc.nextIn).SwapInfo})
			if branch.GetReserves()[tc.index].Int64() != 200 || sibling.GetReserves()[tc.index].Int64() != 100 {
				t.Fatal("stale allocation changed another branch")
			}
			full := quote(sibling, 1000)
			if full.RemainingTokenAmountIn.Amount.Int64() != 1000-tc.nextIn || full.TokenAmountOut.Amount.Int64() != tc.nextOut {
				t.Fatal("partial capacity", full)
			}
		})
	}
}

func TestFeePoliciesNeedFreshSnapshotAfterAllocation(t *testing.T) {
	s := trackedTiers(t, false, []map[string]any{{"fee": 300, "buy": "100", "sell": "100"}})
	q, err := s.CalcAmountOut(pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: base, Amount: big.NewInt(10)}, TokenOut: cash})
	if err != nil {
		t.Fatal(err)
	}
	clone := s.CloneState()
	clone.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: q.SwapInfo})
	if len(clone.CanSwapTo(base)) != 0 || len(clone.CanSwapTo(cash)) != 0 || len(s.CanSwapTo(base)) != 1 {
		t.Fatal("reused unverified fee tiers")
	}
}

// Mined payouts and per-tier reserves from tools/record-kyber-inventory.mjs.
func TestRemainingInventoryMatchesEVM(t *testing.T) {
	raw, err := os.ReadFile("testdata/remaining-inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		State json.RawMessage
		Cases []struct {
			TokenIn, TokenOut string
			Swaps             []struct {
				Request, Spent, Received uint256.Int
				Reserves                 []uint256.Int
			}
		}
	}
	if err = json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	var st snapshot
	if err = json.Unmarshal(record.State, &st); err != nil {
		t.Fatal(err)
	}
	var sell, buy uint256.Int
	for i := range st.Tiers {
		sell.Add(&sell, &st.Tiers[i].Sell)
		buy.Add(&buy, &st.Tiers[i].Buy)
	}
	entityPool := entity.Pool{Address: st.Market, BlockNumber: st.Block, Extra: string(record.State), Tokens: []*entity.PoolToken{{Address: st.Base}, {Address: st.Quote}}, Reserves: entity.PoolReserves{sell.Dec(), buy.Dec()}}
	root, err := NewSimulator(pool.FactoryParams{EntityPool: entityPool, ChainID: 31337})
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Cases) != 2 {
		t.Fatal("expected both swap directions")
	}
	for _, side := range record.Cases {
		s := root.CloneState().(*Simulator)
		if len(side.Swaps) != 2 {
			t.Fatal("expected both sequential swaps")
		}
		for _, swap := range side.Swaps {
			q, err := s.CalcAmountOut(pool.CalcAmountOutParams{TokenAmountIn: pool.TokenAmount{Token: side.TokenIn, Amount: swap.Request.ToBig()}, TokenOut: side.TokenOut})
			if err != nil {
				t.Fatal(err)
			}
			spent := new(big.Int).Sub(swap.Request.ToBig(), q.RemainingTokenAmountIn.Amount)
			if spent.Cmp(swap.Spent.ToBig()) != 0 || q.TokenAmountOut.Amount.Cmp(swap.Received.ToBig()) != 0 {
				t.Fatalf("EVM mismatch: spent %s, received %s", spent, q.TokenAmountOut.Amount)
			}
			s.UpdateBalance(pool.UpdateBalanceParams{SwapInfo: q.SwapInfo})
			if len(s.book.tiers) != len(swap.Reserves) {
				t.Fatal("missing EVM tiers")
			}
			for i, tier := range s.book.tiers {
				reserve := tier.Buy
				if s.GetTokenIndex(side.TokenIn) == 1 {
					reserve = tier.Sell
				}
				if !reserve.Eq(&swap.Reserves[i]) {
					t.Fatalf("fee %d: EVM reserve %s, simulated %s", tier.Fee, swap.Reserves[i].Dec(), reserve.Dec())
				}
			}
		}
	}
}
