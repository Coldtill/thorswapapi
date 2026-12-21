package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldtill/thorswapapi/internal/api"
	"github.com/coldtill/thorswapapi/internal/config"
	"github.com/coldtill/thorswapapi/internal/midgard"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/swap"
	"github.com/coldtill/thorswapapi/internal/testutil"
	"github.com/coldtill/thorswapapi/internal/thornode"
	"github.com/coldtill/thorswapapi/internal/wallet"
)

const (
	btcVault = "bc1qvaultvaultvaultvaultvaultvaultvaultvau"
	usdt     = "ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7"
)

type harness struct {
	t      *testing.T
	fake   *testutil.Fake
	cfg    *config.Config
	svc    *swap.Service
	srv    *httptest.Server
	dbPath string
	db     *store.Store

	mu  sync.Mutex
	now time.Time
}

func testConfig() *config.Config {
	return &config.Config{
		ChainID: "thorchain-1", AddressHRP: "thor", GasLimit: 600_000_000,
		PrivateKey:        strings.Repeat("11", 32),
		StreamingInterval: 1, StreamingQuantity: 0,
		MaxAmountDeviationBps: 500, MaxLimitDriftBps: 10, MaxRegistrations: 3,
		OneClickAssetIDs: true, IncludeDepositMemo: true,
		PollInterval: time.Second, DeadlineMargin: 30 * time.Minute, MinDeadlineWindow: 5 * time.Minute,
		LateDepositGrace: 24 * time.Hour, RegistrationWait: 2 * time.Second, ChainStateCacheTTL: 0, // the test clock stands still, so never cache
		HTTPTimeout: 5 * time.Second,
	}
}

func newHarness(t *testing.T, opts ...func(*config.Config)) *harness {
	t.Helper()
	h := &harness{t: t, fake: testutil.NewFake(), cfg: testConfig(), now: time.Now(), dbPath: filepath.Join(t.TempDir(), "swaps.db")}
	for _, o := range opts {
		o(h.cfg)
	}
	// Other parties have used references up to 49999. The service has to
	// discover that; tests rely on the first BTC quote receiving 50000.
	h.fake.SetNextRef("BTC.BTC", 50000)
	h.start()
	t.Cleanup(func() {
		h.srv.Close()
		h.db.Close()
		h.fake.Close()
	})
	return h
}

// start (re)creates the service on top of the same database file.
func (h *harness) start() {
	h.t.Helper()
	h.cfg.ThornodeURL, h.cfg.MidgardURL = h.fake.Server.URL, h.fake.Server.URL
	db, err := store.Open(h.dbPath)
	if err != nil {
		h.t.Fatal(err)
	}
	var w *wallet.Wallet
	if h.cfg.PrivateKey != "" {
		if w, err = wallet.FromPrivateKeyHex(h.cfg.PrivateKey, h.cfg.AddressHRP); err != nil {
			h.t.Fatal(err)
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.db = db
	h.svc = swap.New(h.cfg, thornode.New(h.cfg.ThornodeURL, h.cfg.HTTPTimeout), midgard.New(h.cfg.MidgardURL, h.cfg.HTTPTimeout), db, w, log)
	h.svc.SetClock(h.clock)
	h.srv = httptest.NewServer(api.New(h.svc, h.cfg.APIKeys, log))
}

func (h *harness) restart() {
	h.srv.Close()
	h.db.Close()
	h.start()
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *harness) tick() { h.svc.Tick(h.t.Context()) }

type obj map[string]any

// at walks a dotted path through decoded JSON.
func (o obj) at(path string) any {
	var cur any = map[string]any(o)
	for _, key := range strings.Split(path, ".") {
		switch v := cur.(type) {
		case map[string]any:
			cur = v[key]
		case []any:
			var i int
			fmt.Sscanf(key, "%d", &i)
			if i >= len(v) {
				return nil
			}
			cur = v[i]
		default:
			return nil
		}
	}
	return cur
}

func (o obj) str(path string) string {
	if v := o.at(path); v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

func (h *harness) do(method, path string, body any, headers ...string) (int, obj) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.srv.URL+path, rd)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	out := obj{}
	if len(data) > 0 && data[0] == '[' {
		var list []any
		_ = json.Unmarshal(data, &list)
		out["list"] = list
	} else if err := json.Unmarshal(data, &out); err != nil {
		h.t.Fatalf("%s %s: non-JSON response %q", method, path, data)
	}
	return resp.StatusCode, out
}

func (h *harness) request(overrides obj) obj {
	req := obj{
		"dry": false, "swapType": "EXACT_INPUT", "slippageTolerance": 100,
		"originAsset": "nep141:btc.omft.near", "depositType": "ORIGIN_CHAIN",
		"destinationAsset": "nep141:ltc.omft.near", "amount": "5000000",
		"refundTo": "bc1qrefund", "refundType": "ORIGIN_CHAIN",
		"recipient": "ltc1qrecipient", "recipientType": "DESTINATION_CHAIN",
		"deadline": h.clock().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	for k, v := range overrides {
		if v == nil {
			delete(req, k)
		} else {
			req[k] = v
		}
	}
	return req
}

// quote issues a quote and fails the test unless it succeeds.
func (h *harness) quote(overrides obj) obj {
	h.t.Helper()
	status, resp := h.do("POST", "/v0/quote", h.request(overrides))
	if status != 200 {
		h.t.Fatalf("quote failed: %d %v", status, resp)
	}
	return resp
}

func (h *harness) status(q obj) obj {
	h.t.Helper()
	code, resp := h.do("GET", "/v0/status?depositAddress="+url.QueryEscape(q.str("quote.depositAddress"))+"&depositMemo="+url.QueryEscape(q.str("quote.depositMemo")), nil)
	if code != 200 {
		h.t.Fatalf("status failed: %d %v", code, resp)
	}
	return resp
}

func (h *harness) wantStatus(q obj, want string) obj {
	h.t.Helper()
	st := h.status(q)
	if got := st.str("status"); got != want {
		h.t.Fatalf("status = %s, want %s (details %v)", got, want, st["swapDetails"])
	}
	return st
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// ltcOut is the fake's BTC->LTC pricing: 45000/40, a 0.2% fee, then the
// 0.006 LTC outbound fee.
func ltcOut(sats int64) int64 { return sats*1125*998/1000 - 600000 }

func TestTokens(t *testing.T) {
	h := newHarness(t)
	code, resp := h.do("GET", "/v0/tokens", nil)
	eq(t, "status", code, 200)
	byID := map[string]map[string]any{}
	for _, v := range resp["list"].([]any) {
		tok := v.(map[string]any)
		byID[tok["assetId"].(string)] = tok
	}
	btc := byID["nep141:btc.omft.near"]
	if btc == nil {
		t.Fatalf("BTC missing from %v", byID)
	}
	eq(t, "btc decimals", btc["decimals"], 8)
	eq(t, "btc blockchain", btc["blockchain"], "btc")
	eq(t, "btc symbol", btc["symbol"], "BTC")
	eq(t, "btc price", btc["price"], 45000)
	if btc["priceUpdatedAt"] == "" {
		t.Error("priceUpdatedAt missing")
	}
	eq(t, "eth decimals", byID["nep141:eth.omft.near"]["decimals"], 18)
	tether := byID["nep141:eth-0xdac17f958d2ee523a2206206994597c13d831ec7.omft.near"]
	eq(t, "usdt decimals", tether["decimals"], 6)
	eq(t, "usdt contract", tether["contractAddress"], "0xdac17f958d2ee523a2206206994597c13d831ec7")
	if byID["GAIA.ATOM"] == nil || byID["THOR.RUNE"] == nil {
		t.Error("assets without a 1Click id should be listed in THORChain notation")
	}
}

func TestDryQuote(t *testing.T) {
	h := newHarness(t)
	q := h.quote(obj{"dry": true})
	eq(t, "amountIn", q.str("quote.amountIn"), "5000000")
	eq(t, "amountInFormatted", q.str("quote.amountInFormatted"), "0.05")
	eq(t, "amountInUsd", q.str("quote.amountInUsd"), "2250.0000")
	eq(t, "amountOut", q.str("quote.amountOut"), ltcOut(5000000))
	eq(t, "minAmountOut", q.str("quote.minAmountOut"), ltcOut(5000000)*99/100)
	eq(t, "timeEstimate", q.str("quote.timeEstimate"), 36)
	for _, absent := range []string{"depositAddress", "depositMemo", "deadline", "timeWhenInactive"} {
		if q.at("quote."+absent) != nil {
			t.Errorf("dry quote must not contain %s", absent)
		}
	}
	if q.str("correlationId") == "" || q.str("timestamp") == "" || !strings.HasPrefix(q.str("signature"), "ed25519:") {
		t.Errorf("envelope incomplete: %v", q)
	}
	eq(t, "echoed request", q.str("quoteRequest.originAsset"), "nep141:btc.omft.near")
	if h.fake.Broadcasts != 0 {
		t.Error("a dry quote must not register anything")
	}
}

func TestSuccessfulSwap(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)

	// The payable amount carries the reference in its last five digits.
	eq(t, "depositAddress", q.str("quote.depositAddress"), btcVault)
	eq(t, "amountIn", q.str("quote.amountIn"), "5050000")
	eq(t, "amountInFormatted", q.str("quote.amountInFormatted"), "0.0505")
	eq(t, "minAmountIn", q.str("quote.minAmountIn"), "5050000")
	eq(t, "depositMemo", q.str("quote.depositMemo"), "r:50000")
	eq(t, "amountOut", q.str("quote.amountOut"), ltcOut(5050000))
	minOut := ltcOut(5050000) * 99 / 100
	eq(t, "minAmountOut", q.str("quote.minAmountOut"), minOut)
	eq(t, "withdrawFee", q.str("quote.withdrawFee"), 600000)
	eq(t, "refundFee", q.str("quote.refundFee"), 1000)
	wantDeadline := h.clock().Add(time.Hour).UTC().Format("2006-01-02T15:04:05") // request deadline is well inside the reference lifetime
	if !strings.HasPrefix(q.str("quote.deadline"), wantDeadline) || q.str("quote.timeWhenInactive") != q.str("quote.deadline") {
		t.Errorf("deadline = %s / %s, want %s", q.str("quote.deadline"), q.str("quote.timeWhenInactive"), wantDeadline)
	}

	// One registration, signed correctly, with recipient, refund address and
	// a limit that adds the outbound fee back on top of the minimum output.
	eq(t, "broadcasts", h.fake.Broadcasts, 1)
	if h.fake.BadSignature {
		t.Fatal("the fake rejected the transaction signature")
	}
	eq(t, "registered memo", h.fake.LastMemo, fmt.Sprintf("REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qrecipient/bc1qrefund:%d/1/0", minOut+600000))

	st := h.wantStatus(q, "PENDING_DEPOSIT")
	eq(t, "correlationId", st.str("correlationId"), q.str("correlationId"))
	eq(t, "embedded quote", st.str("quoteResponse.quote.amountIn"), "5050000")
	for _, arr := range []string{"intentHashes", "nearTxHashes", "originChainTxHashes", "destinationChainTxHashes"} {
		if list, ok := st.at("swapDetails." + arr).([]any); !ok || len(list) != 0 {
			t.Errorf("swapDetails.%s must be an empty array, got %v", arr, st.at("swapDetails."+arr))
		}
	}

	// The customer pays exactly the quoted amount; THORChain matches it.
	const deposit = "AA11000000000000000000000000000000000000000000000000000000000001"
	if !h.fake.ObserveDeposit(deposit, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("the quoted amount did not resolve to the registered reference")
	}
	h.tick()
	st = h.wantStatus(q, "PROCESSING")
	eq(t, "depositedAmount", st.str("swapDetails.depositedAmount"), "5050000")
	eq(t, "origin tx", st.str("swapDetails.originChainTxHashes.0.hash"), strings.ToLower(deposit))
	eq(t, "origin tx url", st.str("swapDetails.originChainTxHashes.0.explorerUrl"), "https://mempool.space/tx/"+strings.ToLower(deposit))

	// THORChain pays out slightly less than quoted.
	paid := ltcOut(5050000) - 5000000
	h.fake.SettleSwap(deposit, "LTC.LTC", paid, "ltc1qrecipient", "BB22000000000000000000000000000000000000000000000000000000000002", 0, "")
	h.tick()
	st = h.wantStatus(q, "SUCCESS")
	eq(t, "amountIn", st.str("swapDetails.amountIn"), "5050000")
	eq(t, "amountInFormatted", st.str("swapDetails.amountInFormatted"), "0.0505")
	eq(t, "amountOut", st.str("swapDetails.amountOut"), paid)
	eq(t, "amountOutFormatted", st.str("swapDetails.amountOutFormatted"), "56.642875")
	eq(t, "destination tx", st.str("swapDetails.destinationChainTxHashes.0.hash"), "bb22000000000000000000000000000000000000000000000000000000000002")
	eq(t, "slippage", st.str("swapDetails.slippage"), 8)
	if st.at("swapDetails.refundedAmount") != nil {
		t.Error("a clean swap must not report a refund")
	}

	// A finished swap is not polled again.
	calls := h.fake.QuoteCalls
	h.tick()
	h.wantStatus(q, "SUCCESS")
	eq(t, "extra upstream quotes", h.fake.QuoteCalls, calls)
}
