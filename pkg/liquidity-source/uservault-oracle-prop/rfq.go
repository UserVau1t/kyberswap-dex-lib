// Package vaultquote connects a Kyber DexLib RFQ leg to the prototype Vault quote API.
package vaultquote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// Endpoint is the operator-configured origin of the Vault API.
type Client struct {
	Endpoint string
	HTTP     *http.Client
}

var _ pool.IPoolSingleRFQ = (*Client)(nil)

type Leg struct {
	Pool        common.Address
	Recipient   common.Address
	Calldata    hexutil.Bytes
	Deadline    int64
	AdapterData hexutil.Bytes
}

var requestArgs = func() abi.Arguments {
	// Request is a static tuple. Its fields occupy consecutive words in the ABI head.
	types := []string{"bool", "uint256", "uint256", "uint256", "uint256", "uint256", "uint256", "uint16", "address", "bytes[]"}
	var args abi.Arguments
	for _, name := range types {
		t, err := abi.NewType(name, "", nil)
		if err != nil {
			panic(err)
		}
		args = append(args, abi.Argument{Type: t})
	}
	return args
}()

func validAddress(s string) bool {
	return common.IsHexAddress(s) && common.HexToAddress(s) != (common.Address{})
}

func (c Client) RFQ(ctx context.Context, p pool.RFQParams) (*pool.RFQResult, error) {
	if !validAddress(p.PoolID) || !validAddress(p.TokenIn) || !validAddress(p.TokenOut) ||
		strings.EqualFold(p.TokenIn, p.TokenOut) || !validAddress(p.RFQRecipient) ||
		p.SwapAmount == nil || p.SwapAmount.Sign() <= 0 || p.SwapAmount.BitLen() > 256 {
		return nil, errors.New("invalid Vault leg")
	}
	payload, err := json.Marshal(map[string]string{"tokenIn": p.TokenIn, "tokenOut": p.TokenOut,
		"market": p.PoolID, "amountIn": p.SwapAmount.String(), "recipient": p.RFQRecipient})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Endpoint, "/")+"/api/v1/aggregator/quote", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Vault quote HTTP %d", res.StatusCode)
	}
	var q struct {
		ChainID                                                                                   uint
		Market, TokenIn, TokenOut, Side, AmountIn, AmountOut, RemainingAmountIn, Spender, Version string
		Proofs                                                                                    []hexutil.Bytes
		MaxTiers                                                                                  uint16
		Deadline                                                                                  int64
		Transaction                                                                               struct {
			To, Value string
			Data      hexutil.Bytes
		}
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 128*1024)).Decode(&q); err != nil {
		return nil, err
	}
	// Firm signatures bind the exact output. An individually quoted leg can see
	// cheaper inventory that an earlier leg of this same route has already taken.
	var marginal struct {
		MarginalOut string `json:"marginalOut"`
	}
	if p.SwapInfo != nil {
		raw, err := json.Marshal(p.SwapInfo)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &marginal); err != nil {
			return nil, err
		}
	}
	if marginal.MarginalOut != "" && marginal.MarginalOut != q.AmountOut {
		return nil, errors.New("firm output differs from the remaining Vault allocation; request one combined Vault leg")
	}
	out, ok := new(big.Int).SetString(q.AmountOut, 10)
	version, vok := new(big.Int).SetString(q.Version, 10)
	if len(q.Proofs) != 2 || len(q.Proofs[0]) != 11*32 || len(q.Proofs[1]) != 97 || !ok || out.Sign() <= 0 || out.BitLen() > 256 || !vok || version.Sign() < 0 || version.BitLen() > 256 ||
		q.ChainID != uint(p.NetworkID) || !strings.EqualFold(q.Market, p.PoolID) ||
		!strings.EqualFold(q.Spender, p.PoolID) || !strings.EqualFold(q.Transaction.To, p.PoolID) ||
		!strings.EqualFold(q.TokenIn, p.TokenIn) || !strings.EqualFold(q.TokenOut, p.TokenOut) ||
		q.AmountIn != p.SwapAmount.String() || q.RemainingAmountIn != "0" || q.Transaction.Value != "0" ||
		q.Deadline <= time.Now().Unix() || q.MaxTiers == 0 || q.MaxTiers > 1001 ||
		(q.Side != "BUY" && q.Side != "SELL") || (p.AmountOut != nil && out.Cmp(p.AmountOut) < 0) {
		return nil, errors.New("Vault leg no longer matches the requested route")
	}
	buy := q.Side == "BUY"
	method := "execute"
	if buy {
		method = "executeQuoteAmount"
	}
	sig := method + "((bool,uint256,uint256,uint256,uint256,uint256,uint256,uint16,address),bytes[])"
	recipient := common.HexToAddress(p.RFQRecipient)
	args, err := requestArgs.Pack(buy, p.SwapAmount, p.SwapAmount, out, p.SwapAmount, big.NewInt(q.Deadline), version, q.MaxTiers, recipient, [][]byte{q.Proofs[0], q.Proofs[1]})
	if err != nil {
		return nil, err
	}
	expected := append(crypto.Keccak256([]byte(sig))[:4:4], args...)
	if !bytes.Equal(q.Transaction.Data, expected) {
		return nil, errors.New("unexpected Vault settlement calldata")
	}
	// The Solidity adapter constructs the call from these bounds and Kyber's actual allocation.
	adapterArgs := abi.Arguments{requestArgs[8], requestArgs[0], requestArgs[3], requestArgs[6], requestArgs[5], requestArgs[7], requestArgs[9]}
	market := common.HexToAddress(p.PoolID)
	encoded, err := adapterArgs.Pack(market, buy, out, version, big.NewInt(q.Deadline), q.MaxTiers, [][]byte{q.Proofs[0], q.Proofs[1]})
	if err != nil {
		return nil, err
	}
	return &pool.RFQResult{NewAmountOut: out, Extra: Leg{Pool: market, Recipient: recipient, Calldata: expected, Deadline: q.Deadline, AdapterData: encoded}}, nil
}
