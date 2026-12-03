package vaultquote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/entity"
	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
	poollist "github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool/list"
	pooltracker "github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool/tracker"
	"github.com/holiman/uint256"
)

const DexType = "uservault-oracle-prop"

type SourceConfig struct {
	Endpoint string
	ChainID  uint
}
type Source struct{ Config SourceConfig }

func newSource(c *SourceConfig) *Source { return &Source{*c} }

var _ = poollist.RegisterFactoryC(DexType, newSource)
var _ = pooltracker.RegisterFactoryC(DexType, newSource)
var _ = pool.RegisterFactory(DexType, NewSimulator)

func (s Source) get(ctx context.Context, path string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(s.Config.Endpoint, "/")+"/api/v1/aggregator/"+path, nil)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 8 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("Vault source HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(dest)
}

type pair struct {
	Market, Base, Quote         string
	BaseDecimals, QuoteDecimals uint8
}

func (s Source) GetNewPools(ctx context.Context, cursor []byte) ([]entity.Pool, []byte, error) {
	seen := map[string]bool{}
	if len(cursor) > 0 {
		if err := json.Unmarshal(cursor, &seen); err != nil || seen == nil {
			return nil, cursor, errors.New("invalid discovery cursor")
		}
	}
	var page struct {
		ChainID uint
		Pools   []pair
	}
	if err := s.get(ctx, "pools", &page); err != nil {
		return nil, cursor, err
	}
	if page.ChainID != s.Config.ChainID {
		return nil, cursor, errors.New("wrong discovery chain")
	}
	var discovered []entity.Pool
	for _, p := range page.Pools {
		id := strings.ToLower(p.Market)
		if !validAddress(id) || !validAddress(p.Base) || !validAddress(p.Quote) || strings.EqualFold(p.Base, p.Quote) {
			return nil, cursor, errors.New("invalid market")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		discovered = append(discovered, entity.Pool{Address: id, Type: DexType, Exchange: DexType, Reserves: entity.PoolReserves{"0", "0"}, Tokens: []*entity.PoolToken{
			{Address: strings.ToLower(p.Base), Swappable: true}, {Address: strings.ToLower(p.Quote), Swappable: true}}})
	}
	next, err := json.Marshal(seen)
	return discovered, next, err
}

type tier struct {
	Fee       uint64
	Buy, Sell uint256.Int
}
type snapshot struct {
	ChainID                                        uint
	Market, Base, Quote, Hash, Version, SourceHash string
	Block                                          uint64
	Timestamp, Expires                             int64
	Rate                                           []uint256.Int
	Tiers                                          []tier
	FixedFees                                      bool
}

func (s Source) GetNewPoolState(ctx context.Context, p entity.Pool, _ pool.GetNewPoolStateParams) (entity.Pool, error) {
	if !validAddress(p.Address) || len(p.Tokens) != 2 || p.Tokens[0] == nil || p.Tokens[1] == nil {
		return entity.Pool{}, errors.New("invalid Vault entity")
	}
	var st snapshot
	if err := s.get(ctx, "state?market="+p.Address, &st); err != nil {
		return entity.Pool{}, err
	}
	if st.ChainID != s.Config.ChainID || !strings.EqualFold(p.Address, st.Market) || !strings.EqualFold(p.Tokens[0].Address, st.Base) ||
		!strings.EqualFold(p.Tokens[1].Address, st.Quote) || st.Block < p.BlockNumber {
		return entity.Pool{}, errors.New("different Vault state")
	}
	reserves, err := tierReserves(st.Tiers)
	if err != nil {
		return entity.Pool{}, err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return entity.Pool{}, err
	}
	p.BlockNumber = st.Block
	p.Timestamp = st.Timestamp
	p.Extra = string(raw)
	p.Reserves = reserves
	return p, nil
}

// Each search branch shares its immutable inventory until it commits a quote.
type remainingInventory struct {
	tiers    []tier
	adjusted bool
}

var errMath = errors.New("Vault amount exceeds uint256")

func tierReserves(tiers []tier) (entity.PoolReserves, error) {
	var sell, buy uint256.Int
	for i := range tiers {
		if _, over := sell.AddOverflow(&sell, &tiers[i].Sell); over {
			return nil, errMath
		}
		if _, over := buy.AddOverflow(&buy, &tiers[i].Buy); over {
			return nil, errMath
		}
	}
	return entity.PoolReserves{sell.Dec(), buy.Dec()}, nil
}

func NewSimulator(params pool.FactoryParams) (*Simulator, error) {
	p := params.EntityPool
	var st snapshot
	if err := json.Unmarshal([]byte(p.Extra), &st); err != nil {
		return nil, err
	}
	if len(st.Rate) != 2 || st.Rate[0].IsZero() || st.Rate[1].IsZero() || st.ChainID != uint(params.ChainID) ||
		st.Block == 0 || st.Block != p.BlockNumber || st.Expires <= st.Timestamp || len(st.Tiers) > 1001 || len(p.Tokens) != 2 ||
		p.Tokens[0] == nil || p.Tokens[1] == nil || len(p.Reserves) != 2 || !strings.EqualFold(p.Address, st.Market) ||
		!strings.EqualFold(p.Tokens[0].Address, st.Base) || !strings.EqualFold(p.Tokens[1].Address, st.Quote) {
		return nil, errors.New("invalid Vault snapshot")
	}
	for i, t := range st.Tiers {
		if t.Fee > 1000 || (i > 0 && st.Tiers[i-1].Fee >= t.Fee) {
			return nil, errors.New("invalid Vault fee tiers")
		}
	}
	expected, err := tierReserves(st.Tiers)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(p.Reserves, expected) {
		return nil, errors.New("Vault reserves differ from fee tiers")
	}
	if params.Opts.StaleCheck && time.Now().Unix() >= st.Expires {
		return nil, errors.New("expired Vault snapshot")
	}
	return &Simulator{Pool: pool.FromEntity(p), state: st, book: &remainingInventory{tiers: st.Tiers}, staleCheck: params.Opts.StaleCheck}, nil
}
func (s *Simulator) CloneState() pool.IPoolSimulator { v := *s; return &v }

type allocation struct{ Market, Version string }

type tierDebit struct {
	index  int
	amount uint256.Int
}
type quotedAllocation struct {
	allocation
	MarginalOut string `json:"marginalOut,omitempty"`
	book        *remainingInventory
	buy         bool
	debits      []tierDebit
}

func (s *Simulator) UpdateBalance(p pool.UpdateBalanceParams) {
	fill, ok := p.SwapInfo.(quotedAllocation)
	if !ok || fill.book != s.book || fill.book == nil {
		return
	}
	if !s.state.FixedFees {
		// Inventory-based fees may move groups between tiers after a fill.
		// Old snapshots without the fixed-fee flag use the same single-allocation fallback.
		s.book = nil
		s.Info.Reserves = []*big.Int{new(big.Int), new(big.Int)}
		return
	}
	tiers := slices.Clone(s.book.tiers)
	outputIndex := 1
	if fill.buy {
		outputIndex = 0
	}
	available := new(big.Int).Set(s.Info.Reserves[outputIndex])
	for _, d := range fill.debits {
		reserve := &tiers[d.index].Buy
		if fill.buy {
			reserve = &tiers[d.index].Sell
		}
		reserve.Sub(reserve, &d.amount)
		available.Sub(available, d.amount.ToBig())
	}
	// Firm quotes come from the pinned snapshot. Input and reinvested fees from
	// hypothetical legs are not additional inventory that the signer can promise.
	s.Info.Reserves = slices.Clone(s.Info.Reserves)
	s.Info.Reserves[outputIndex] = available
	s.book = &remainingInventory{tiers: tiers, adjusted: true}
}
func (s *Simulator) GetMetaInfo(_, _ string) any {
	return struct {
		allocation
		BlockNumber uint64 `json:"blockNumber"`
	}{allocation{s.state.Market, s.state.Version}, s.state.Block}
}
func (s *Simulator) CanSwapTo(input string) []string {
	i := s.GetTokenIndex(strings.ToLower(input))
	if s.book == nil || i < 0 || (s.staleCheck && time.Now().Unix() >= s.state.Expires) || s.Info.Reserves[1-i].Sign() == 0 {
		return nil
	}
	return []string{s.Info.Tokens[1-i]}
}
func (s *Simulator) CanSwapFrom(output string) []string {
	i := s.GetTokenIndex(strings.ToLower(output))
	if i < 0 {
		return nil
	}
	in := s.Info.Tokens[1-i]
	if len(s.CanSwapTo(in)) == 0 {
		return nil
	}
	return []string{in}
}
func mulDiv(a, b, d *uint256.Int, ceil bool) (*uint256.Int, error) {
	v, over := new(uint256.Int).MulDivOverflow(a, b, d)
	if over {
		return nil, errMath
	}
	if ceil && !new(uint256.Int).MulMod(a, b, d).IsZero() {
		if _, over = v.AddOverflow(v, uint256.NewInt(1)); over {
			return nil, errMath
		}
	}
	return v, nil
}

// Full-width comparison caps before dividing a huge request, as LiquidityPool._leg does.
func capacity(amount, n, d, cap *uint256.Int) *uint256.Int {
	v, over := new(uint256.Int).MulDivOverflow(amount, n, d)
	if over || v.Gt(cap) {
		return cap.Clone()
	}
	return v
}
func (s *Simulator) CalcAmountOut(p pool.CalcAmountOutParams) (*pool.CalcAmountOutResult, error) {
	input := strings.ToLower(p.TokenAmountIn.Token)
	outputs := s.CanSwapTo(input)
	if len(outputs) != 1 || !strings.EqualFold(outputs[0], p.TokenOut) || p.TokenAmountIn.Amount == nil || p.TokenAmountIn.Amount.Sign() <= 0 {
		return nil, errors.New("unavailable Vault direction")
	}
	remaining, over := uint256.FromBig(p.TokenAmountIn.Amount)
	if over {
		return nil, errMath
	}
	total, fees := new(uint256.Int), new(uint256.Int)
	n, d := &s.state.Rate[0], &s.state.Rate[1]
	buy := s.GetTokenIndex(input) == 1
	den := uint256.NewInt(10000)
	fill := quotedAllocation{allocation: allocation{s.state.Market, s.state.Version}, book: s.book, buy: buy}
	for i := range s.book.tiers {
		t := &s.book.tiers[i]
		var size *uint256.Int
		if buy {
			budget, e := mulDiv(remaining, den, uint256.NewInt(10000+t.Fee), false)
			if e != nil {
				return nil, e
			}
			size = capacity(budget, d, n, &t.Sell)
		} else {
			// Solidity accepts the entire input only when its unrounded value fits.
			size = capacity(&t.Buy, d, n, remaining)
		}
		if size.IsZero() {
			continue
		}
		nominal, e := mulDiv(size, n, d, buy)
		if e != nil {
			return nil, e
		}
		fee, e := mulDiv(nominal, uint256.NewInt(t.Fee), den, true)
		if e != nil {
			return nil, e
		}
		if nominal.IsZero() || (!buy && fee.Cmp(nominal) >= 0) {
			continue
		}
		spent := size
		out := new(uint256.Int).Sub(nominal, fee)
		if buy {
			spent, over = new(uint256.Int).AddOverflow(nominal, fee)
			if over {
				return nil, errMath
			}
			out = size
		}
		if spent.Gt(remaining) {
			return nil, errMath
		}
		debit := nominal // For a sale, the fee comes out of the pool's quote inventory as well.
		if buy {
			debit = size
		}
		fill.debits = append(fill.debits, tierDebit{i, *debit})
		remaining.Sub(remaining, spent)
		if _, over = total.AddOverflow(total, out); over {
			return nil, errMath
		}
		if _, over = fees.AddOverflow(fees, fee); over {
			return nil, errMath
		}
		if remaining.IsZero() {
			break
		}
	}
	if total.IsZero() {
		return nil, errors.New("no executable Vault liquidity")
	}
	if s.book.adjusted {
		fill.MarginalOut = total.Dec()
	}
	return &pool.CalcAmountOutResult{TokenAmountOut: &pool.TokenAmount{Token: p.TokenOut, Amount: total.ToBig()},
		RemainingTokenAmountIn: &pool.TokenAmount{Token: input, Amount: remaining.ToBig()}, Fee: &pool.TokenAmount{Token: s.Info.Tokens[1], Amount: fees.ToBig()},
		// The two ORBIO fork executions used 503,227 and 532,400 gas inside the adapter.
		Gas: 535000, SwapInfo: fill}, nil
}
