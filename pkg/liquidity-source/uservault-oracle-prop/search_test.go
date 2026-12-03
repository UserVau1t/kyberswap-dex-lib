package vaultquote

import (
	"context"
	"errors"
	"math/big"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
)

type Split struct{ VaultIn, VaultOut, ExternalIn, ExternalOut *big.Int }

func (s Split) Output() *big.Int { return new(big.Int).Add(s.VaultOut, s.ExternalOut) }

type ExternalQuote func(context.Context, *big.Int) (*big.Int, error)

// Search the two direct sources by total ERC20 output. Every probe starts from the
// same snapshot. Use the amount the simulated Vault actually consumes, including dust.
func Search(ctx context.Context, v pool.IPoolSimulator, input, output string, budget *big.Int, external ExternalQuote) (Split, error) {
	if budget == nil || budget.Sign() <= 0 {
		return Split{}, errors.New("invalid route budget")
	}
	quoteVault := func(request *big.Int) (*big.Int, *big.Int) {
		if v == nil || request.Sign() == 0 {
			return new(big.Int), new(big.Int)
		}
		q, err := pool.CalcAmountOut(ctx, v, pool.TokenAmount{Token: input, Amount: request}, output, nil)
		if err != nil || q == nil || !q.IsValid() {
			return new(big.Int), new(big.Int)
		}
		used := new(big.Int).Set(request)
		if q.RemainingTokenAmountIn != nil {
			used.Sub(used, q.RemainingTokenAmountIn.Amount)
		}
		return used, q.TokenAmountOut.Amount
	}
	cap, _ := quoteVault(budget)
	var best Split
	seen := map[string]bool{}
	probe := func(target *big.Int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		used, out := quoteVault(target)
		if used.Sign() < 0 || used.Cmp(budget) > 0 {
			return errors.New("invalid simulated input")
		}
		if seen[used.String()] {
			return nil
		}
		seen[used.String()] = true
		left := new(big.Int).Sub(budget, used)
		other := new(big.Int)
		if left.Sign() > 0 {
			var err error
			other, err = external(ctx, left)
			if err != nil || other == nil || other.Sign() <= 0 {
				// Skip this allocation if the external venue cannot supply its remainder.
				return ctx.Err()
			}
		}
		s := Split{used, out, left, other}
		if best.VaultIn == nil || s.Output().Cmp(best.Output()) > 0 {
			best = s
		}
		return nil
	}
	// Include both extremes and the exact inventory boundary before sampling the interior.
	if err := probe(new(big.Int)); err != nil {
		return Split{}, err
	}
	if err := probe(cap); err != nil {
		return Split{}, err
	}
	const divisions = 16
	for i := int64(1); i < divisions; i++ {
		target := new(big.Int).Quo(new(big.Int).Mul(cap, big.NewInt(i)), big.NewInt(divisions))
		if err := probe(target); err != nil {
			return Split{}, err
		}
	}
	if best.VaultIn == nil {
		return Split{}, errors.New("no complete route")
	}
	step := new(big.Int).Quo(cap, big.NewInt(divisions))
	for i := 0; i < 20 && step.Sign() > 0; i++ {
		step.Quo(step, big.NewInt(2))
		pivot := new(big.Int).Set(best.VaultIn)
		for _, p := range []*big.Int{new(big.Int).Sub(pivot, step), new(big.Int).Add(pivot, step)} {
			if p.Sign() >= 0 && p.Cmp(cap) <= 0 {
				if err := probe(p); err != nil {
					return Split{}, err
				}
			}
		}
	}
	return best, nil
}
