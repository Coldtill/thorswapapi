// Package testutil provides a scriptable in-memory THORNode and Midgard for
// tests. It implements the reference memo rules the service depends on:
// sequential reference assignment, amount-based matching, single use, and
// expiry by block height.
package testutil

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coldtill/thorswapapi/internal/wallet"
)

// Registration is a reference memo held by the fake.
type Registration struct {
	Asset, Memo, Reference, Hash, By string
	Height                           int64
	UsedBy                           []string
}

type coin struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

type tx struct {
	ID          string `json:"id"`
	Chain       string `json:"chain"`
	FromAddress string `json:"from_address"`
	ToAddress   string `json:"to_address"`
	Coins       []coin `json:"coins"`
	Memo        string `json:"memo"`
}

type plannedOut struct {
	Chain     string `json:"chain"`
	ToAddress string `json:"to_address"`
	Coin      coin   `json:"coin"`
	Refund    bool   `json:"refund"`
}

type deposit struct {
	tx       tx
	planned  []plannedOut
	outs     []tx
	settled  bool
	signed   bool
	external bool // has an external outbound (so outbound_signed is reported)
}

// Fake is the fake network. Exported fields may be changed between requests
// while holding no lock only before the server is used; use the methods after.
type Fake struct {
	Server *httptest.Server

	mu            sync.Mutex
	ChainID       string
	Height        int64
	TTL           int64
	MaxRef        int64
	MemolessHalt  bool
	Prices        map[string]float64 // USD per coin
	Decimals      map[string]int     // pool "decimals" (0 = unset)
	RefDecimals   map[string]int     // reference precision when below 8
	OutboundFees  map[string]int64   // 1e8 units, per asset
	Vaults        map[string]string  // chain -> vault address
	HaltedChains  map[string]bool
	SwapFeeBps    int64
	QuoteError    string
	AccountExists bool
	AccountNumber uint64
	Sequence      uint64
	Balance       string
	// FailRegistrations makes broadcasts succeed but never register, like a
	// transaction that runs out of RUNE during execution.
	FailRegistrations bool

	nextRef       map[string]int64
	floor         map[string]int64 // references up to here were taken by "others"
	refStep       map[string]int64
	registrations map[string]*Registration // by hash
	byRef         map[string]*Registration // asset/ref
	deposits      map[string]*deposit
	actions       map[string][]map[string]any
	refunds       map[string][]map[string]any
	failedTxs     map[string]string

	memoBase     int64 // height of the oldest synthetic registration
	MemoLookups  int
	Broadcasts   int
	QuoteCalls   int
	RefundScans  int
	LastMemo     string
	BadSignature bool
}

// NewFake starts a fake network with a few pools and sane defaults.
func NewFake() *Fake {
	f := &Fake{
		ChainID: "thorchain-1", Height: 100000, TTL: 3600, MaxRef: 99999, memoBase: 10,
		Prices: map[string]float64{
			"BTC.BTC": 45000, "LTC.LTC": 40, "ETH.ETH": 1500, "DOGE.DOGE": 0.05, "GAIA.ATOM": 4, "THOR.RUNE": 0.8,
			"ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7": 1,
		},
		Decimals:    map[string]int{"GAIA.ATOM": 6, "ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7": 6},
		RefDecimals: map[string]int{"GAIA.ATOM": 6, "ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7": 6},
		OutboundFees: map[string]int64{
			"BTC.BTC": 1000, "LTC.LTC": 600000, "ETH.ETH": 17000, "DOGE.DOGE": 500000000, "GAIA.ATOM": 26000000, "THOR.RUNE": 2000000,
			"ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7": 300000000,
		},
		Vaults: map[string]string{
			"BTC": "bc1qvaultvaultvaultvaultvaultvaultvaultvau", "LTC": "ltc1qvaultvaultvaultvaultvaultvaultvaultva",
			"ETH": "0xefe6e355bb28a53668fd3a835f82a7b4ce3bc205", "DOGE": "D9GuaBBfxJpR38aWpHacP7p6VGoA4czy4k",
			"GAIA": "cosmos194d269y7agguvnt0vsh58equln7ra3wmmkvs8n",
		},
		HaltedChains:  map[string]bool{},
		SwapFeeBps:    20,
		AccountExists: true, AccountNumber: 77, Sequence: 5, Balance: "500000000",
		nextRef:       map[string]int64{},
		floor:         map[string]int64{},
		refStep:       map[string]int64{},
		registrations: map[string]*Registration{},
		byRef:         map[string]*Registration{},
		deposits:      map[string]*deposit{},
		actions:       map[string][]map[string]any{},
		refunds:       map[string][]map[string]any{},
		failedTxs:     map[string]string{},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the fake.
func (f *Fake) Close() { f.Server.Close() }

// Lock runs fn with the fake's state locked, for changing exported fields.
func (f *Fake) Lock(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// SetNextRef sets the reference the next registration for asset receives, as
// if other parties had registered every reference before it.
func (f *Fake) SetNextRef(asset string, ref int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextRef[asset] = ref
	f.floor[asset] = ref - 1
}

// SetRefStep makes each registration for asset advance the counter by step,
// as if step-1 other registrations landed in between.
func (f *Fake) SetRefStep(asset string, step int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refStep[asset] = step
}

// Registrations returns all registrations in no particular order.
func (f *Fake) Registrations() []Registration {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Registration, 0, len(f.registrations))
	for _, r := range f.registrations {
		out = append(out, *r)
	}
	return out
}

// RegistrationByRef returns the registration currently holding a reference.
func (f *Fake) RegistrationByRef(asset, ref string) (Registration, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.byRef[asset+"/"+ref]
	if !ok {
		return Registration{}, false
	}
	return *r, true
}

// MarkUsed records hash as the transaction that consumed a reference.
func (f *Fake) MarkUsed(asset, ref, hash string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.byRef[asset+"/"+ref]; ok {
		r.UsedBy = append(r.UsedBy, hash)
	}
}

// Advance moves the chain forward by a number of blocks.
func (f *Fake) Advance(blocks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Height += blocks
}

func chainOf(asset string) string { c, _, _ := strings.Cut(asset, "."); return c }

func (f *Fake) refWidth() int { return len(strconv.FormatInt(f.MaxRef, 10)) }

func (f *Fake) modulus() int64 {
	m := int64(1)
	for i := 0; i < f.refWidth(); i++ {
		m *= 10
	}
	return m
}

// extractRef mirrors THORNode's ExtractReferenceFromAmount.
func (f *Fake) extractRef(asset string, amount int64) string {
	if d, ok := f.RefDecimals[asset]; ok && d < 8 {
		for i := d; i < 8; i++ {
			amount /= 10
		}
	}
	ref := amount % f.modulus()
	if ref == 0 {
		return ""
	}
	return fmt.Sprintf("%0*d", f.refWidth(), ref)
}

// ObserveDeposit simulates THORChain observing a memo-less transfer of
// amount (1e8 units) to the vault. It reports whether the amount resolved to
// a live reference. Unmatched deposits are queued for a refund.
func (f *Fake) ObserveDeposit(hash, asset string, amount int64, from string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := &deposit{tx: tx{
		ID: hash, Chain: chainOf(asset), FromAddress: from, ToAddress: f.Vaults[chainOf(asset)],
		Coins: []coin{{Asset: asset, Amount: strconv.FormatInt(amount, 10)}},
	}}
	f.deposits[hash] = d
	ref := f.extractRef(asset, amount)
	reg, ok := f.byRef[asset+"/"+ref]
	live := ok && ref != "" && !f.MemolessHalt && f.Height > reg.Height && f.Height <= reg.Height+f.TTL && len(reg.UsedBy) == 0
	if !live {
		d.planned = []plannedOut{{Chain: d.tx.Chain, ToAddress: from, Coin: coin{Asset: asset, Amount: strconv.FormatInt(amount, 10)}, Refund: true}}
		d.external = true
		return false
	}
	reg.UsedBy = append(reg.UsedBy, hash)
	d.tx.Memo = reg.Memo
	return true
}

// ObserveDepositWithMemo simulates a deposit THORChain resolved to an
// arbitrary memo (for example somebody else's reference).
func (f *Fake) ObserveDepositWithMemo(hash, asset string, amount int64, from, memo string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deposits[hash] = &deposit{tx: tx{
		ID: hash, Chain: chainOf(asset), FromAddress: from, ToAddress: f.Vaults[chainOf(asset)],
		Coins: []coin{{Asset: asset, Amount: strconv.FormatInt(amount, 10)}}, Memo: memo,
	}}
}

func (f *Fake) action(kind, hash string, in *deposit, outs []tx, reason string) map[string]any {
	legs := []map[string]any{}
	for _, o := range outs {
		legs = append(legs, map[string]any{"address": o.ToAddress, "coins": o.Coins, "txID": o.ID})
	}
	meta := map[string]any{}
	if kind == "refund" {
		meta["refund"] = map[string]any{"reason": reason, "memo": in.tx.Memo}
	} else {
		meta["swap"] = map[string]any{"memo": in.tx.Memo}
	}
	return map[string]any{
		"date": strconv.FormatInt(time.Now().UnixNano(), 10), "height": strconv.FormatInt(f.Height, 10),
		"type": kind, "status": "success", "metadata": meta, "out": legs,
		"in": []map[string]any{{"address": in.tx.FromAddress, "coins": in.tx.Coins, "txID": hash}},
	}
}

// SettleSwap completes a deposit with an outbound of outAmount (1e8 units)
// to the recipient. refundAmount > 0 adds a partial refund, as a streaming
// swap that hit its limit part-way would.
func (f *Fake) SettleSwap(hash, outAsset string, outAmount int64, to, outHash string, refundAmount int64, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.deposits[hash]
	out := tx{ID: outHash, Chain: chainOf(outAsset), ToAddress: to, Memo: "OUT:" + hash,
		Coins: []coin{{Asset: outAsset, Amount: strconv.FormatInt(outAmount, 10)}}}
	d.planned = []plannedOut{{Chain: out.Chain, ToAddress: to, Coin: out.Coins[0]}}
	d.outs = []tx{out}
	f.actions[hash] = []map[string]any{f.action("swap", hash, d, d.outs, "")}
	if refundAmount > 0 {
		asset := d.tx.Coins[0].Asset
		ref := tx{ID: outHash + "FF", Chain: d.tx.Chain, ToAddress: d.tx.FromAddress, Memo: "REFUND:" + hash,
			Coins: []coin{{Asset: asset, Amount: strconv.FormatInt(refundAmount, 10)}}}
		d.planned = append(d.planned, plannedOut{Chain: ref.Chain, ToAddress: ref.ToAddress, Coin: ref.Coins[0], Refund: true})
		d.outs = append(d.outs, ref)
		f.actions[hash] = append(f.actions[hash], f.action("refund", hash, d, []tx{ref}, reason))
	}
	d.settled, d.signed, d.external = true, true, chainOf(outAsset) != "THOR"
}

// SettleRefund completes a deposit with a refund of refundAmount (1e8 units).
func (f *Fake) SettleRefund(hash string, refundAmount int64, refundHash, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.deposits[hash]
	asset := d.tx.Coins[0].Asset
	ref := tx{ID: refundHash, Chain: d.tx.Chain, ToAddress: d.tx.FromAddress, Memo: "REFUND:" + hash,
		Coins: []coin{{Asset: asset, Amount: strconv.FormatInt(refundAmount, 10)}}}
	d.planned = []plannedOut{{Chain: ref.Chain, ToAddress: ref.ToAddress, Coin: ref.Coins[0], Refund: true}}
	d.outs = []tx{ref}
	d.settled, d.signed, d.external = true, true, true
	a := f.action("refund", hash, d, d.outs, reason)
	f.actions[hash] = []map[string]any{a}
	f.refunds[asset] = append([]map[string]any{a}, f.refunds[asset]...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func grpcError(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"code": 3, "message": msg + ": invalid request", "details": []any{}})
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	switch {
	case p == "/thorchain/pools":
		var pools []map[string]any
		for asset, price := range f.Prices {
			if asset == "THOR.RUNE" {
				continue
			}
			pools = append(pools, map[string]any{"asset": asset, "status": "Available", "decimals": f.Decimals[asset],
				"asset_tor_price": strconv.FormatInt(int64(price*1e8), 10)})
		}
		writeJSON(w, 200, pools)
	case p == "/thorchain/inbound_addresses":
		var out []map[string]any
		for chain, addr := range f.Vaults {
			fee := f.OutboundFees[chain+"."+chain]
			if chain == "GAIA" {
				fee = f.OutboundFees["GAIA.ATOM"]
			}
			out = append(out, map[string]any{"chain": chain, "address": addr, "halted": f.HaltedChains[chain],
				"global_trading_paused": false, "chain_trading_paused": false,
				"outbound_fee": strconv.FormatInt(fee, 10), "dust_threshold": "1000"})
		}
		writeJSON(w, 200, out)
	case p == "/thorchain/mimir":
		m := map[string]int64{"MEMOLESSTXNCOST": 2000000}
		if f.MemolessHalt {
			m["HALTMEMOLESS"] = 1
		}
		writeJSON(w, 200, m)
	case p == "/thorchain/constants":
		writeJSON(w, 200, map[string]any{"int_64_values": map[string]int64{
			"MemolessTxnTTL": f.TTL, "MemolessTxnRefCount": f.MaxRef, "MemolessTxnMaxUse": 1, "BlockTimeMs": 6000}})
	case p == "/thorchain/network":
		writeJSON(w, 200, map[string]string{"native_tx_fee_rune": "2000000",
			"rune_price_in_tor": strconv.FormatInt(int64(f.Prices["THOR.RUNE"]*1e8), 10)})
	case p == "/thorchain/lastblock":
		writeJSON(w, 200, []map[string]any{{"chain": "BTC", "thorchain": f.Height}})
	case p == "/thorchain/quote/swap":
		f.quote(w, r)
	case strings.HasPrefix(p, "/thorchain/memo/"):
		f.memo(w, strings.TrimPrefix(p, "/thorchain/memo/"))
	case strings.HasPrefix(p, "/thorchain/tx/status/"):
		f.txStatus(w, strings.TrimPrefix(p, "/thorchain/tx/status/"))
	case strings.HasPrefix(p, "/cosmos/auth/v1beta1/accounts/"):
		if !f.AccountExists {
			writeJSON(w, 404, map[string]any{"code": 5, "message": "account " + strings.TrimPrefix(p, "/cosmos/auth/v1beta1/accounts/") + " not found"})
			return
		}
		writeJSON(w, 200, map[string]any{"account": map[string]string{
			"account_number": strconv.FormatUint(f.AccountNumber, 10), "sequence": strconv.FormatUint(f.Sequence, 10)}})
	case strings.HasPrefix(p, "/cosmos/bank/v1beta1/balances/"):
		writeJSON(w, 200, map[string]any{"balances": []map[string]string{{"denom": "rune", "amount": f.Balance}}})
	case p == "/cosmos/tx/v1beta1/txs" && r.Method == http.MethodPost:
		f.broadcast(w, r)
	case strings.HasPrefix(p, "/cosmos/tx/v1beta1/txs/"):
		hash := strings.TrimPrefix(p, "/cosmos/tx/v1beta1/txs/")
		if log, ok := f.failedTxs[hash]; ok {
			writeJSON(w, 200, map[string]any{"tx_response": map[string]any{"code": 99, "raw_log": log}})
			return
		}
		writeJSON(w, 404, map[string]any{"code": 5, "message": "tx not found: " + hash})
	case p == "/v2/actions":
		q := r.URL.Query()
		list := []map[string]any{}
		if id := q.Get("txid"); id != "" {
			list = append(list, f.actions[id]...)
		} else if q.Get("type") == "refund" {
			f.RefundScans++
			list = append(list, f.refunds[q.Get("asset")]...)
		}
		writeJSON(w, 200, map[string]any{"actions": list, "count": strconv.Itoa(len(list))})
	default:
		writeJSON(w, 404, map[string]string{"message": "fake: no route " + p})
	}
}

func (f *Fake) quote(w http.ResponseWriter, r *http.Request) {
	f.QuoteCalls++
	q := r.URL.Query()
	from, to := q.Get("from_asset"), q.Get("to_asset")
	if f.QuoteError != "" && from != "THOR.RUNE" {
		grpcError(w, f.QuoteError)
		return
	}
	if dest := q.Get("destination"); strings.HasPrefix(dest, "bad") {
		grpcError(w, "bad destination address: unable to parse address: "+dest)
		return
	}
	pf, okFrom := f.Prices[from]
	pt, okTo := f.Prices[to]
	if !okFrom || !okTo {
		grpcError(w, "pool does not exist")
		return
	}
	amount, _ := strconv.ParseInt(q.Get("amount"), 10, 64)
	if amount < 1000 {
		grpcError(w, "amount less than dust threshold")
		return
	}
	gross := new(big.Float).Mul(big.NewFloat(float64(amount)), big.NewFloat(pf/pt))
	gross.Mul(gross, big.NewFloat(float64(10000-f.SwapFeeBps)/10000))
	if bps, _ := strconv.ParseInt(q.Get("affiliate_bps"), 10, 64); bps > 0 {
		gross.Mul(gross, big.NewFloat(float64(10000-bps)/10000))
	}
	out, _ := gross.Int64()
	out -= f.OutboundFees[to]
	if out < 0 {
		out = 0
	}
	minIn := int64(float64(f.OutboundFees[to]) * pt / pf * 4)
	writeJSON(w, 200, map[string]any{
		"inbound_address": f.Vaults[chainOf(from)], "inbound_confirmation_seconds": 600, "outbound_delay_seconds": 30,
		"fees":   map[string]any{"asset": to, "outbound": strconv.FormatInt(f.OutboundFees[to], 10), "slippage_bps": f.SwapFeeBps},
		"expiry": time.Now().Add(15 * time.Minute).Unix(), "dust_threshold": "1000",
		"recommended_min_amount_in": strconv.FormatInt(minIn, 10),
		"expected_amount_out":       strconv.FormatInt(out, 10),
		"streaming_swap_seconds":    6, "total_swap_seconds": 636,
	})
}

func (f *Fake) regJSON(r *Registration) map[string]any {
	used := r.UsedBy
	if used == nil {
		used = []string{}
	}
	return map[string]any{"asset": r.Asset, "memo": r.Memo, "reference": r.Reference, "height": strconv.FormatInt(r.Height, 10),
		"registration_hash": r.Hash, "registered_by": r.By, "used_by_txs": used}
}

func (f *Fake) memo(w http.ResponseWriter, rest string) {
	f.MemoLookups++
	if asset, ref, ok := strings.Cut(rest, "/"); ok {
		if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
			ref = fmt.Sprintf("%0*d", f.refWidth(), n)
		}
		if r, ok := f.byRef[asset+"/"+ref]; ok {
			writeJSON(w, 200, f.regJSON(r))
			return
		}
		// Slots other parties used: they exist, in registration order.
		if n, err := strconv.ParseInt(ref, 10, 64); err == nil && n >= 1 && n <= f.floor[asset] {
			writeJSON(w, 200, f.regJSON(&Registration{Asset: asset, Memo: "=:ETH.ETH:0xsomeoneelse", Reference: ref,
				Hash: fmt.Sprintf("%064X", n), By: "thor1other", Height: f.memoBase + n/100}))
			return
		}
		grpcError(w, "reference memo not found for asset "+asset+" and reference "+ref)
		return
	}
	// By hash: THORNode stops answering once the slot has been recycled.
	if r, ok := f.registrations[rest]; ok && f.byRef[r.Asset+"/"+r.Reference] == r {
		writeJSON(w, 200, f.regJSON(r))
		return
	}
	grpcError(w, "reference memo not found for hash: "+rest)
}

func (f *Fake) txStatus(w http.ResponseWriter, hash string) {
	d, ok := f.deposits[hash]
	if !ok {
		writeJSON(w, 200, map[string]any{"stages": map[string]any{"inbound_observed": map[string]any{"started": false, "completed": false}}})
		return
	}
	stages := map[string]any{
		"inbound_observed":  map[string]any{"completed": true},
		"inbound_finalised": map[string]any{"completed": true},
		"swap_status":       map[string]any{"pending": !d.settled && d.tx.Memo != ""},
		"swap_finalised":    map[string]any{"completed": d.settled || d.tx.Memo == ""},
	}
	if d.external {
		stages["outbound_signed"] = map[string]any{"completed": d.signed}
	}
	writeJSON(w, 200, map[string]any{"tx": d.tx, "planned_out_txs": d.planned, "out_txs": d.outs, "stages": stages})
}

func (f *Fake) broadcast(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TxBytes string `json:"tx_bytes"`
		Mode    string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		grpcError(w, "bad request")
		return
	}
	raw, err := base64.StdEncoding.DecodeString(req.TxBytes)
	if err != nil {
		grpcError(w, "bad tx bytes")
		return
	}
	reject := func(codespace string, code int, log string) {
		writeJSON(w, 200, map[string]any{"tx_response": map[string]any{"txhash": wallet.TxHash(raw), "code": code, "codespace": codespace, "raw_log": log}})
	}
	d, err := wallet.DecodeDepositTx(raw)
	if err != nil || d.TypeURL != "/types.MsgDeposit" {
		reject("sdk", 2, "tx parse error")
		return
	}
	if !f.AccountExists {
		reject("sdk", 9, "account not found")
		return
	}
	if d.Sequence != f.Sequence {
		reject("sdk", 32, fmt.Sprintf("account sequence mismatch, expected %d, got %d: incorrect account sequence", f.Sequence, d.Sequence))
		return
	}
	if !d.VerifySignature(f.ChainID, f.AccountNumber) {
		f.BadSignature = true
		reject("sdk", 4, "signature verification failed; please verify account number and chain-id: unauthorized")
		return
	}
	f.Sequence++
	f.Broadcasts++
	f.LastMemo = d.Memo
	hash := wallet.TxHash(raw)
	parts := strings.SplitN(d.Memo, ":", 3)
	if len(parts) != 3 || !strings.EqualFold(parts[0], "REFERENCE") || len(d.Memo) > 250 || d.CoinAmount != "0" {
		f.failedTxs[hash] = "invalid memo"
	} else if f.FailRegistrations {
		f.failedTxs[hash] = "insufficient RUNE balance to pay memoless transaction cost of 2000000"
	} else {
		asset := parts[1]
		next := f.nextRef[asset]
		if next == 0 {
			next = 1
		}
		reg := &Registration{Asset: asset, Memo: parts[2], Reference: fmt.Sprintf("%0*d", f.refWidth(), next), Hash: hash, Height: f.Height}
		reg.By, _ = wallet.Bech32Encode("thor", d.Signer)
		f.registrations[hash] = reg
		f.byRef[asset+"/"+reg.Reference] = reg
		step := f.refStep[asset]
		if step < 1 {
			step = 1
		}
		f.floor[asset] = next + step - 1
		next += step
		if next > f.MaxRef {
			next = 1
		}
		f.nextRef[asset] = next
		f.Height++ // the registration is included in a block
	}
	writeJSON(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 0}})
}
