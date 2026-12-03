package vaultquote

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/KyberNetwork/kyberswap-dex-lib/pkg/source/pool"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

const base = "0x33e8a3e73bfeb324a40164730c3659827f2cd3e8"
const cash = "0x5fc5360d0400a0fd4f2af552add042d716f1d168"
const recipient = "0x0000000000000000000000000000000000000001"

func TestRFQ(t *testing.T) {
	p := pool.RFQParams{NetworkID: 31337, PoolID: "0x0000000000000000000000000000000000000002", TokenIn: base, TokenOut: cash,
		RFQRecipient: recipient, SwapAmount: big.NewInt(100), AmountOut: big.NewInt(90)}
	proof := make([]byte, 11*32)
	proof[0] = 1
	ticket := make([]byte, 97)
	deadline := time.Now().Unix() + 40
	args, err := requestArgs.Pack(false, p.SwapAmount, p.SwapAmount, big.NewInt(90), p.SwapAmount, big.NewInt(deadline),
		big.NewInt(2), uint16(1), common.HexToAddress(recipient), [][]byte{proof, ticket})
	if err != nil {
		t.Fatal(err)
	}
	data := append(crypto.Keccak256([]byte("execute((bool,uint256,uint256,uint256,uint256,uint256,uint256,uint16,address),bytes[])"))[:4:4], args...)
	tx := map[string]any{"to": p.PoolID, "value": "0", "data": hexutil.Encode(data)}
	reply := map[string]any{"chainId": 31337, "market": p.PoolID, "spender": p.PoolID, "tokenIn": base, "tokenOut": cash, "side": "SELL",
		"amountIn": "100", "amountOut": "90", "remainingAmountIn": "0", "version": "2", "maxTiers": 1, "deadline": deadline, "transaction": tx, "proofs": []string{hexutil.Encode(proof), hexutil.Encode(ticket)}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["recipient"] != recipient || body["market"] != p.PoolID || body["amountIn"] != "100" ||
			r.Method != "POST" || r.URL.Path != "/api/v1/aggregator/quote" {
			t.Error("wrong API request")
		}
		json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	c := Client{Endpoint: server.URL, HTTP: server.Client()}
	result, err := c.RFQ(context.Background(), p)
	if err != nil || result.NewAmountOut.Int64() != 90 {
		t.Fatalf("firm quote: %v", err)
	}
	leg := result.Extra.(Leg)
	for _, info := range []any{quotedAllocation{MarginalOut: "89"}, map[string]any{"marginalOut": "89"}} {
		request := p
		request.SwapInfo = info
		if _, err := c.RFQ(context.Background(), request); err == nil {
			t.Fatal("returned a firm signature for an incompatible marginal fill")
		}
	}
	request := p
	request.SwapInfo = quotedAllocation{MarginalOut: "90"}
	if _, err := c.RFQ(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	word := func(i int) *big.Int { return new(big.Int).SetBytes(leg.AdapterData[32*i : 32*(i+1)]) }
	if len(leg.AdapterData) != 27*32 || word(0).Cmp(common.HexToAddress(p.PoolID).Big()) != 0 ||
		word(1).Sign() != 0 || word(2).Int64() != 90 || word(3).Int64() != 2 ||
		word(4).Int64() != deadline || word(5).Int64() != 1 {
		t.Fatal("settlement adapter bounds differ from the firm RFQ")
	}
	for _, tc := range []struct {
		key   string
		value any
	}{{"proofs", []string{}}, {"chainId", 4663}, {"remainingAmountIn", "1"}, {"amountOut", "89"},
		{"deadline", int64(1)}, {"spender", base}} {
		old := reply[tc.key]
		reply[tc.key] = tc.value
		if _, err = c.RFQ(context.Background(), p); err == nil {
			t.Fatal("accepted invalid " + tc.key)
		}
		reply[tc.key] = old
	}
	tx["data"] = "0x1234"
	if _, err = c.RFQ(context.Background(), p); err == nil {
		t.Fatal("accepted substituted calldata")
	}
}

func TestLocalVault(t *testing.T) {
	market := os.Getenv("KYBER_TEST_VAULT")
	if market == "" {
		t.Skip("set KYBER_TEST_VAULT for a running local prototype")
	}
	c := Client{Endpoint: "http://127.0.0.1:18741"}
	for _, buy := range []bool{true, false} {
		p := pool.RFQParams{NetworkID: 31337, PoolID: market, TokenIn: base, TokenOut: cash, SwapAmount: big.NewInt(1e18), RFQRecipient: recipient}
		if buy {
			p.TokenIn, p.TokenOut, p.SwapAmount = cash, base, big.NewInt(20_000000)
		}
		result, err := c.RFQ(context.Background(), p)
		if err != nil || result.NewAmountOut.Sign() <= 0 {
			t.Fatalf("live buy=%t: %v", buy, err)
		}
	}
}
