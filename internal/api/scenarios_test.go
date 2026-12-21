package api_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coldtill/thorswapapi/internal/config"
)

const (
	hashA = "A100000000000000000000000000000000000000000000000000000000000001"
	hashB = "B200000000000000000000000000000000000000000000000000000000000002"
	hashC = "C300000000000000000000000000000000000000000000000000000000000003"
)

// The price moved past the registered limit: THORChain refunds the deposit.
func TestRefundedSwap(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	if !h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("deposit did not match")
	}
	h.tick()
	h.wantStatus(q, "PROCESSING")
	h.fake.SettleRefund(hashA, 5049000, hashB, "emit asset 5500000000 less than price limit 5613194625")
	h.tick()
	st := h.wantStatus(q, "REFUNDED")
	eq(t, "refundedAmount", st.str("swapDetails.refundedAmount"), "5049000")
	eq(t, "refundedAmountFormatted", st.str("swapDetails.refundedAmountFormatted"), "0.05049")
	eq(t, "refundReason", st.str("swapDetails.refundReason"), "emit asset 5500000000 less than price limit 5613194625")
	eq(t, "depositedAmount", st.str("swapDetails.depositedAmount"), "5050000")
	eq(t, "refund tx listed on the origin chain", st.str("swapDetails.originChainTxHashes.1.hash"), strings.ToLower(hashB))
	if st.at("swapDetails.amountOut") != nil || len(st.at("swapDetails.destinationChainTxHashes").([]any)) != 0 {
		t.Error("a refunded swap must not report an output")
	}
}

// The customer sends the wrong amount, so the deposit carries no valid
// reference. The service cannot see it until the client reports the hash;
// from then on it follows THORChain's refund.
func TestWrongAmountIsRefunded(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)

	submit := obj{"txHash": "0x" + strings.ToLower(hashA), "depositAddress": q.str("quote.depositAddress"), "memo": q.str("quote.depositMemo")}
	code, st := h.do("POST", "/v0/deposit/submit", submit)
	eq(t, "submit status code", code, 200)
	eq(t, "status before THORChain sees the tx", st.str("status"), "KNOWN_DEPOSIT_TX")
	h.tick()
	h.wantStatus(q, "KNOWN_DEPOSIT_TX")

	// 0.05 BTC flat instead of 0.0505: reference digits 00000 are invalid.
	if h.fake.ObserveDeposit(hashA, "BTC.BTC", 5000000, "bc1qcustomer") {
		t.Fatal("a wrong amount must not match the reference")
	}
	h.tick()
	st = h.wantStatus(q, "PROCESSING")
	eq(t, "depositedAmount", st.str("swapDetails.depositedAmount"), "5000000")

	h.fake.SettleRefund(hashA, 4999000, hashB, "")
	h.tick()
	st = h.wantStatus(q, "REFUNDED")
	eq(t, "refundReason", st.str("swapDetails.refundReason"), "DEPOSIT_NOT_MATCHED")
	eq(t, "refundedAmount", st.str("swapDetails.refundedAmount"), "4999000")

	// The reference was never consumed.
	reg, _ := h.fake.RegistrationByRef("BTC.BTC", "50000")
	eq(t, "reference uses", len(reg.UsedBy), 0)

	// Submitting again after the fact just returns the final state.
	code, st = h.do("POST", "/v0/deposit/submit", submit)
	eq(t, "resubmit code", code, 200)
	eq(t, "resubmit status", st.str("status"), "REFUNDED")
}

// A payment that arrives after the reference expired is refunded by
// THORChain. Nobody reports the hash; the service finds the refund in Midgard
// by the exact amount.
func TestLateDepositIsDetectedAndRefunded(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)

	// Still payable right up to the reference's expiry, well past the quote deadline.
	h.advance(5 * time.Hour)
	h.tick()
	h.wantStatus(q, "PENDING_DEPOSIT")

	h.advance(70 * time.Minute)
	h.fake.Advance(3700)
	h.tick()
	h.wantStatus(q, "FAILED")

	if h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("an expired reference must not match")
	}
	h.fake.SettleRefund(hashA, 5049000, hashB, "invalid memo: reference memo expired")
	h.advance(2 * time.Minute)
	h.tick()
	st := h.wantStatus(q, "REFUNDED")
	eq(t, "refundReason", st.str("swapDetails.refundReason"), "invalid memo: reference memo expired")
	eq(t, "refundedAmount", st.str("swapDetails.refundedAmount"), "5049000")
	eq(t, "deposit tx", st.str("swapDetails.originChainTxHashes.0.hash"), strings.ToLower(hashA))
}

// A late payment inside the reference lifetime still executes: the quote
// deadline is advisory, the reference is what THORChain honours.
func TestDepositAfterDeadlineButBeforeExpiryStillSwaps(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil) // deadline in one hour
	h.advance(3 * time.Hour)
	h.fake.Advance(1800)
	if !h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("the reference should still be live")
	}
	h.fake.SettleSwap(hashA, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB, 0, "")
	h.tick()
	h.wantStatus(q, "SUCCESS")
}

func TestExpiryWithoutDeposit(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.advance(6*time.Hour + time.Minute)
	h.fake.Advance(3700)
	h.tick()
	h.wantStatus(q, "FAILED")
	if active, _ := h.db.Active(t.Context()); len(active) != 1 {
		t.Fatal("an expired swap must stay monitored during the late-deposit grace period")
	}
	h.advance(25 * time.Hour)
	h.tick()
	h.wantStatus(q, "FAILED")
	if active, _ := h.db.Active(t.Context()); len(active) != 0 {
		t.Fatal("the swap should be closed once the grace period is over")
	}
}

// A streaming swap that hits its limit part-way pays out what it swapped and
// refunds the rest.
func TestPartialSwapWithRefund(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer")
	h.fake.SettleSwap(hashA, "LTC.LTC", 3000000000, "ltc1qrecipient", hashB, 2000000, "swap has been completed")
	h.tick()
	st := h.wantStatus(q, "SUCCESS")
	eq(t, "amountOut", st.str("swapDetails.amountOut"), "3000000000")
	eq(t, "refundedAmount", st.str("swapDetails.refundedAmount"), "2000000")
	eq(t, "refundReason", st.str("swapDetails.refundReason"), "swap has been completed")
}

// A deposit whose amount happens to carry someone else's live reference is
// executed under their instructions. That is neither a success nor a refund.
func TestDepositMatchingAnotherReference(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDepositWithMemo(hashA, "BTC.BTC", 5012345, "bc1qcustomer", "=:ETH.ETH:0xsomeoneelse")
	h.do("POST", "/v0/deposit/submit", obj{"txHash": hashA, "depositAddress": q.str("quote.depositAddress"), "memo": q.str("quote.depositMemo")})
	h.fake.SettleSwap(hashA, "ETH.ETH", 150000000, "0xsomeoneelse", hashB, 0, "")
	h.tick()
	st := h.wantStatus(q, "FAILED")
	eq(t, "refundReason", st.str("swapDetails.refundReason"), "DEPOSIT_MATCHED_ANOTHER_REFERENCE")
	if st.at("swapDetails.amountOut") != nil || len(st.at("swapDetails.destinationChainTxHashes").([]any)) != 0 {
		t.Error("someone else's output must not be reported as this swap's")
	}
}

func TestSubmitRejectsForeignAssetAndReuse(t *testing.T) {
	h := newHarness(t)
	q1 := h.quote(nil)
	q2 := h.quote(nil)
	sub := func(q obj, hash string) (int, obj) {
		return h.do("POST", "/v0/deposit/submit", obj{"txHash": hash, "depositAddress": q.str("quote.depositAddress"), "memo": q.str("quote.depositMemo")})
	}
	if code, _ := sub(q1, hashA); code != 200 {
		t.Fatal("submit failed")
	}
	code, resp := sub(q2, hashA)
	eq(t, "reusing a hash on another swap", code, 400)
	if !strings.Contains(resp.str("message"), "another swap") {
		t.Errorf("message = %q", resp.str("message"))
	}

	// A transaction in a different asset is dropped and the swap keeps waiting.
	h.fake.ObserveDepositWithMemo(hashC, "LTC.LTC", 100000000, "ltc1qx", "")
	sub(q2, hashC)
	h.tick()
	h.wantStatus(q2, "PENDING_DEPOSIT")

	code, _ = h.do("POST", "/v0/deposit/submit", obj{"depositAddress": btcVault})
	eq(t, "missing txHash", code, 400)
	code, _ = h.do("POST", "/v0/deposit/submit", obj{"txHash": hashB, "depositAddress": "bc1qunknown"})
	eq(t, "unknown address", code, 404)
}

// Every quote on a chain shares the vault address, so the address alone is
// only enough while a single swap uses it.
func TestStatusLookup(t *testing.T) {
	h := newHarness(t)
	code, resp := h.do("GET", "/v0/status?depositAddress=bc1qnothing", nil)
	eq(t, "unknown address", code, 404)
	eq(t, "404 message", resp.str("message"), "Deposit address not found")
	code, _ = h.do("GET", "/v0/status", nil)
	eq(t, "missing address", code, 400)

	q1 := h.quote(nil)
	code, resp = h.do("GET", "/v0/status?depositAddress="+btcVault, nil)
	eq(t, "single swap, address only", code, 200)
	eq(t, "single swap id", resp.str("correlationId"), q1.str("correlationId"))

	q2 := h.quote(nil)
	if q1.str("quote.depositMemo") == q2.str("quote.depositMemo") || q1.str("quote.amountIn") == q2.str("quote.amountIn") {
		t.Fatal("two quotes must get distinct references and amounts")
	}
	code, resp = h.do("GET", "/v0/status?depositAddress="+btcVault, nil)
	eq(t, "ambiguous address", code, 400)
	if !strings.Contains(resp.str("message"), "depositMemo") {
		t.Errorf("the error should point at depositMemo: %q", resp.str("message"))
	}
	for _, memo := range []string{"r:50001", "R:50001", "50001", "050001"} {
		code, resp = h.do("GET", "/v0/status?depositAddress="+btcVault+"&depositMemo="+url.QueryEscape(memo), nil)
		eq(t, "lookup with memo "+memo, code, 200)
		eq(t, "memo "+memo+" resolves q2", resp.str("correlationId"), q2.str("correlationId"))
	}
	code, _ = h.do("GET", "/v0/status?depositAddress="+btcVault+"&depositMemo=r:77777", nil)
	eq(t, "unknown reference", code, 404)
	code, _ = h.do("GET", "/v0/status?depositAddress="+btcVault+"&depositMemo=hello", nil)
	eq(t, "malformed memo", code, 400)
	code, resp = h.do("GET", "/v0/status?correlationId="+q1.str("correlationId"), nil)
	eq(t, "by correlationId", code, 200)
	eq(t, "correlationId resolves q1", resp.str("quoteResponse.quote.depositMemo"), "r:50000")
	// Address comparison is case-insensitive (EVM checksums).
	code, _ = h.do("GET", "/v0/status?depositAddress="+strings.ToUpper(btcVault)+"&depositMemo=r:50000", nil)
	eq(t, "case-insensitive address", code, 200)
}

// On a cold start the service does not know where THORChain's reference
// counter is. It finds out with read-only lookups instead of paying for a
// registration that would carry a mispriced limit.
func TestColdStartLocatesReferenceCounter(t *testing.T) {
	h := newHarness(t)
	h.fake.SetNextRef("BTC.BTC", 31337)
	q := h.quote(obj{"amount": "1200000"})
	eq(t, "registrations", h.fake.Broadcasts, 1)
	eq(t, "reference", q.str("quote.depositMemo"), "r:31337")
	eq(t, "amountIn", q.str("quote.amountIn"), "1231337")
	minOut := ltcOut(1231337) * 99 / 100
	eq(t, "limit priced for the real amount", h.fake.LastMemo,
		fmt.Sprintf("REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qrecipient/bc1qrefund:%d/1/0", minOut+600000))
	if h.fake.MemoLookups > 40 {
		t.Errorf("locating the counter took %d lookups", h.fake.MemoLookups)
	}

	// Warm: no more searching, one registration per quote.
	lookups := h.fake.MemoLookups
	q = h.quote(obj{"amount": "1200000"})
	eq(t, "next reference", q.str("quote.amountIn"), "1231338")
	eq(t, "lookups for a warm quote", h.fake.MemoLookups-lookups, 1)

	// The hint survives a restart through the database.
	h.restart()
	lookups = h.fake.MemoLookups
	q = h.quote(obj{"amount": "1200000"})
	eq(t, "amount after restart", q.str("quote.amountIn"), "1231339")
	eq(t, "lookups after restart", h.fake.MemoLookups-lookups, 1)
	eq(t, "registrations", h.fake.Broadcasts, 3)

	// After a long quiet period the hint is stale and the counter is located again.
	h.advance(2 * time.Hour)
	h.fake.SetNextRef("BTC.BTC", 77001)
	q = h.quote(obj{"amount": "1200000"})
	eq(t, "amount after idle period", q.str("quote.amountIn"), "1177001")
	eq(t, "registrations", h.fake.Broadcasts, 4)

	// A chain where nothing was ever registered starts at 1.
	q = h.quote(obj{"originAsset": "LTC.LTC", "destinationAsset": "BTC.BTC", "amount": "500000000", "recipient": "bc1qr", "refundTo": "ltc1qr"})
	eq(t, "first reference ever", q.str("quote.amountIn"), "500000001")
	eq(t, "registrations", h.fake.Broadcasts, 5)
}

// Other registrants moved the counter since the last quote, so the price
// limit was computed for the wrong amount. A small miss is tolerated; a large
// one is registered again rather than handed out mispriced.
func TestReferencePredictionMiss(t *testing.T) {
	h := newHarness(t)
	h.quote(obj{"amount": "1200000"}) // reference 50000

	// One other registration slipped in: off by one satoshi, well within tolerance.
	h.fake.SetNextRef("BTC.BTC", 50002)
	q := h.quote(obj{"amount": "1200000"})
	eq(t, "registrations with a small miss", h.fake.Broadcasts, 2)
	eq(t, "amount follows the assigned reference", q.str("quote.amountIn"), "1150002")

	// Three thousand slipped in: 0.25% off, beyond the 0.1% tolerance.
	h.fake.SetNextRef("BTC.BTC", 53003)
	q = h.quote(obj{"amount": "1200000"})
	eq(t, "registrations with a large miss", h.fake.Broadcasts, 4)
	eq(t, "reference", q.str("quote.depositMemo"), "r:53004")
	eq(t, "amountIn", q.str("quote.amountIn"), "1153004") // nearest to 1200000 that ends in 53004
	minOut := ltcOut(1153004) * 99 / 100
	eq(t, "minAmountOut", q.str("quote.minAmountOut"), minOut)
	eq(t, "limit priced for the real amount", h.fake.LastMemo,
		fmt.Sprintf("REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qrecipient/bc1qrefund:%d/1/0", minOut+600000))
	// The abandoned registration is not offered to anyone.
	code, _ := h.do("GET", "/v0/status?depositAddress="+btcVault+"&depositMemo=r:53003", nil)
	eq(t, "abandoned reference", code, 404)
}

// If the counter keeps running away, give up rather than spend without bound.
func TestReferenceCounterKeepsJumping(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxRegistrations = 2 })
	h.quote(obj{"amount": "1200000"})
	h.fake.SetRefStep("BTC.BTC", 5000)
	h.fake.SetNextRef("BTC.BTC", 60000)
	code, resp := h.do("POST", "/v0/quote", h.request(obj{"amount": "1200000"}))
	eq(t, "status", code, 503)
	if !strings.Contains(resp.str("message"), "usable swap reference") {
		t.Errorf("message = %q", resp.str("message"))
	}
	eq(t, "registrations are capped", h.fake.Broadcasts, 3)
	// Large amounts are insensitive to the reference and still go through.
	h.quote(obj{"amount": "500000000"})
	eq(t, "registrations", h.fake.Broadcasts, 4)
}

func TestExactOutput(t *testing.T) {
	h := newHarness(t)
	// The merchant wants exactly 50 LTC.
	q := h.quote(obj{"swapType": "EXACT_OUTPUT", "amount": "5000000000", "slippageTolerance": 100})
	eq(t, "minAmountOut is the requested output", q.str("quote.minAmountOut"), "5000000000")
	eq(t, "limit is the requested output plus the outbound fee", h.fake.LastMemo,
		"REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qrecipient/bc1qrefund:5000600000/1/0")
	eq(t, "registrations", h.fake.Broadcasts, 1)

	var amountIn, minIn, amountOut int64
	fmt.Sscan(q.str("quote.amountIn"), &amountIn)
	fmt.Sscan(q.str("quote.minAmountIn"), &minIn)
	fmt.Sscan(q.str("quote.amountOut"), &amountOut)
	if got := ltcOut(minIn); got < 5000000000 || got > 5015000000 {
		t.Errorf("minAmountIn %d yields %d, want just over 5000000000", minIn, got)
	}
	// amountIn = minAmountIn plus the slippage buffer, rounded up to carry the reference.
	buffered := minIn * 10100 / 10000
	if amountIn < buffered || amountIn-buffered >= 100000 || amountIn%100000 != 50000 {
		t.Errorf("amountIn = %d, want the next amount ending in 50000 at or above %d", amountIn, buffered)
	}
	eq(t, "amountOut is priced at the payable amount", amountOut, ltcOut(amountIn))

	// Dry runs do the same sizing without registering.
	d := h.quote(obj{"swapType": "EXACT_OUTPUT", "amount": "5000000000", "dry": true})
	eq(t, "dry minAmountIn", d.str("quote.minAmountIn"), minIn)
	eq(t, "registrations after dry", h.fake.Broadcasts, 1)
}

func TestDecimalHandling(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.AllowTokenOrigins = true })

	// ETH has 18 decimals; references sit in 1e-8 ETH units, so the low ten
	// digits of the wei amount must stay zero.
	h.fake.SetNextRef("ETH.ETH", 50000)
	q := h.quote(obj{"originAsset": "ETH.ETH", "destinationAsset": "BTC.BTC", "amount": "2000000000000000000",
		"recipient": "bc1qrecipient", "refundTo": "0xrefund"})
	eq(t, "eth amountIn", q.str("quote.amountIn"), "2000500000000000000")
	eq(t, "eth amountInFormatted", q.str("quote.amountInFormatted"), "2.0005")
	eq(t, "eth refundFee in wei", q.str("quote.refundFee"), "170000000000000")
	if !h.fake.ObserveDeposit(hashA, "ETH.ETH", 200050000, "0xcustomer") {
		t.Fatal("the ETH amount did not resolve to the reference")
	}

	// A six-decimal asset carries the reference in its own base units.
	h.fake.SetNextRef(usdt, 50000)
	q = h.quote(obj{"originAsset": usdt, "destinationAsset": "BTC.BTC", "amount": "1500000000",
		"recipient": "bc1qrecipient", "refundTo": "0xrefund"})
	// Reference 50000 is already held by the open ETH swap on the same vault
	// address, so the service registers again rather than issue a duplicate.
	eq(t, "usdt reference", q.str("quote.depositMemo"), "r:50001")
	eq(t, "usdt amountIn", q.str("quote.amountIn"), "1499950001")
	if !h.fake.ObserveDeposit(hashB, usdt, 149995000100, "0xcustomer") {
		t.Fatal("the USDT amount did not resolve to the reference")
	}

	// Output amounts are converted to the destination's precision.
	h.fake.SetNextRef("BTC.BTC", 50000)
	q = h.quote(obj{"destinationAsset": "nep141:eth.omft.near", "recipient": "0xrecipient"})
	out := (int64(5050000)*30*998/1000 - 17000)
	eq(t, "eth amountOut in wei", q.str("quote.amountOut"), fmt.Sprintf("%d0000000000", out))
	eq(t, "eth withdrawFee in wei", q.str("quote.withdrawFee"), "170000000000000")
}

func TestRestartKeepsMonitoring(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer")
	h.tick()
	h.wantStatus(q, "PROCESSING")

	h.restart()
	st := h.wantStatus(q, "PROCESSING")
	eq(t, "quote survives restart", st.str("quoteResponse.signature"), q.str("signature"))
	h.fake.SettleSwap(hashA, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB, 0, "")
	h.tick()
	h.wantStatus(q, "SUCCESS")
}

func TestQuoteValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name     string
		override obj
		code     int
		contains string
	}{
		{"missing fields", obj{"recipient": nil, "deadline": nil}, 400, "recipient, deadline"},
		{"non-integer amount", obj{"amount": "0.05"}, 400, "positive integer"},
		{"zero amount", obj{"amount": "0"}, 400, "positive integer"},
		{"unknown origin", obj{"originAsset": "nep141:wrap.near"}, 400, "originAsset nep141:wrap.near is not supported"},
		{"unknown destination", obj{"destinationAsset": "XMR.XMR"}, 400, "destinationAsset XMR.XMR is not supported"},
		{"same asset", obj{"destinationAsset": "BTC.BTC"}, 400, "must differ"},
		{"token origin", obj{"originAsset": usdt, "amount": "1500000000"}, 400, "native coin"},
		{"rune origin", obj{"originAsset": "THOR.RUNE"}, 400, "no deposit address"},
		{"intents deposit", obj{"depositType": "INTENTS"}, 400, "depositType INTENTS"},
		{"intents refund", obj{"refundType": "INTENTS"}, 400, "refundType INTENTS"},
		{"intents recipient", obj{"recipientType": "INTENTS"}, 400, "recipientType INTENTS"},
		{"any input", obj{"swapType": "ANY_INPUT"}, 400, "ANY_INPUT"},
		{"bad swap type", obj{"swapType": "NOPE"}, 400, "swapType"},
		{"bad slippage", obj{"slippageTolerance": 9000}, 400, "slippageTolerance"},
		{"bad deadline", obj{"deadline": "tomorrow"}, 400, "ISO 8601"},
		{"deadline too soon", obj{"deadline": h.clock().Add(time.Minute).UTC().Format(time.RFC3339)}, 400, "in the future"},
		{"memo injection", obj{"recipient": "ltc1q:evil"}, 400, "recipient is not a valid address"},
		{"bad recipient", obj{"recipient": "badaddress"}, 400, "bad destination address"},
		{"bad refund address", obj{"refundTo": "badrefund"}, 400, "refundTo is not a valid BTC address"},
		{"app fees without affiliate", obj{"appFees": []obj{{"recipient": "x.near", "fee": 50}}}, 400, "appFees"},
		{"too small for reference precision", obj{"amount": "200000"}, 400, "minimum is 0.01 BTC"},
		{"below thorchain minimum", obj{"originAsset": "LTC.LTC", "destinationAsset": "BTC.BTC", "amount": "2000000", "recipient": "bc1qr", "refundTo": "ltc1qr"}, 400, "send at least 0.045 LTC"},
		{"valid control", obj{"destinationAsset": "DOGE.DOGE", "recipient": "Dx"}, 200, ""},
	}
	for _, c := range cases {
		code, resp := h.do("POST", "/v0/quote", h.request(c.override))
		if code != c.code || !strings.Contains(resp.str("message"), c.contains) {
			t.Errorf("%s: got %d %q, want %d containing %q", c.name, code, resp.str("message"), c.code, c.contains)
		}
	}
	// None of the rejected requests may have cost a registration.
	eq(t, "registrations", h.fake.Broadcasts, 1)

	code, resp := h.do("POST", "/v0/quote", "not an object")
	eq(t, "non-object body", code, 400)
	eq(t, "error envelope", resp.str("statusCode"), 400)
	code, _ = h.do("GET", "/v0/quote", nil)
	eq(t, "wrong method", code, 404)
	code, resp = h.do("POST", "/v0/generate-intent", obj{})
	eq(t, "unimplemented 1Click route", code, 404)
	eq(t, "404 envelope", resp.str("message"), "Cannot POST /v0/generate-intent")
}

func TestUpstreamConditions(t *testing.T) {
	h := newHarness(t)

	h.fake.Lock(func() { h.fake.HaltedChains["BTC"] = true })
	code, resp := h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "origin halted", code, 503)
	if !strings.Contains(resp.str("message"), "BTC deposits are halted") {
		t.Errorf("message = %q", resp.str("message"))
	}
	h.fake.Lock(func() { h.fake.HaltedChains["BTC"] = false; h.fake.HaltedChains["LTC"] = true })
	code, resp = h.do("POST", "/v0/quote", h.request(obj{"dry": true}))
	eq(t, "destination halted", code, 503)
	eq(t, "destination halted message", resp.str("message"), "LTC is halted on THORChain right now")
	h.fake.Lock(func() { h.fake.HaltedChains["LTC"] = false; h.fake.MemolessHalt = true })
	code, resp = h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "memoless halted", code, 503)
	eq(t, "memoless halted message", resp.str("message"), "memo-less deposits are halted on THORChain right now")
	code, _ = h.do("POST", "/v0/quote", h.request(obj{"dry": true}))
	eq(t, "dry quote while memoless is halted", code, 200)
	h.fake.Lock(func() {
		h.fake.MemolessHalt = false
		h.fake.QuoteError = "failed to simulate swap: trading is halted, can't process swap"
	})
	code, _ = h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "trading halted", code, 503)
	h.fake.Lock(func() { h.fake.QuoteError = "swap destination address is not the same chain as the target asset" })
	code, _ = h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "thornode rejection", code, 400)
	h.fake.Lock(func() { h.fake.QuoteError = "" })
	eq(t, "registrations so far", h.fake.Broadcasts, 0)

	// Another process used the wallet: the cached sequence is stale.
	h.quote(nil)
	h.fake.Lock(func() { h.fake.Sequence += 3 })
	h.quote(nil)
	eq(t, "registrations after sequence recovery", h.fake.Broadcasts, 2)

	// The transaction is accepted but fails on-chain (out of RUNE).
	h.fake.Lock(func() { h.fake.FailRegistrations = true })
	code, resp = h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "failed registration", code, 503)
	if !strings.Contains(resp.str("message"), "insufficient RUNE balance") {
		t.Errorf("message = %q", resp.str("message"))
	}
	h.fake.Lock(func() { h.fake.FailRegistrations = false })
	h.quote(nil) // and it recovers

	h.fake.Lock(func() { h.fake.AccountExists = false })
	h.restart() // drop the cached account
	code, resp = h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "unfunded wallet", code, 503)
	if !strings.Contains(resp.str("message"), "has no RUNE") {
		t.Errorf("message = %q", resp.str("message"))
	}

	h.fake.Close()
	code, _ = h.do("POST", "/v0/quote", h.request(obj{"dry": true}))
	eq(t, "thornode down", code, 503)
	code, resp = h.do("GET", "/healthz", nil)
	eq(t, "health while thornode is down", code, 503)
	eq(t, "health ok flag", resp.str("ok"), false)
}

func TestWithoutWallet(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.PrivateKey = "" })
	h.quote(obj{"dry": true})
	code, resp := h.do("POST", "/v0/quote", h.request(nil))
	eq(t, "non-dry without wallet", code, 503)
	if !strings.Contains(resp.str("message"), "dry quotes") {
		t.Errorf("message = %q", resp.str("message"))
	}
	code, resp = h.do("GET", "/healthz", nil)
	eq(t, "health", code, 200)
	eq(t, "canIssueQuotes", resp.str("canIssueQuotes"), false)
}

func TestHealth(t *testing.T) {
	h := newHarness(t)
	h.quote(nil)
	code, resp := h.do("GET", "/healthz", nil)
	eq(t, "health", code, 200)
	eq(t, "canIssueQuotes", resp.str("canIssueQuotes"), true)
	eq(t, "walletRune", resp.str("walletRune"), "5")
	eq(t, "pending swaps", resp.str("swaps.PENDING_DEPOSIT"), 1)
	if !strings.HasPrefix(resp.str("walletAddress"), "thor1") {
		t.Errorf("walletAddress = %q", resp.str("walletAddress"))
	}
}

func TestAuth(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.APIKeys = []string{"key-one", "key-two"} })
	dry := h.request(obj{"dry": true})
	code, resp := h.do("POST", "/v0/quote", dry)
	eq(t, "no key", code, 401)
	eq(t, "401 body", resp.str("message"), "Unauthorized")
	code, _ = h.do("POST", "/v0/quote", dry, "X-API-Key", "wrong")
	eq(t, "wrong key", code, 401)
	code, _ = h.do("POST", "/v0/quote", dry, "X-API-Key", "key-one")
	eq(t, "X-API-Key", code, 200)
	code, _ = h.do("POST", "/v0/quote", dry, "Authorization", "Bearer key-two")
	eq(t, "bearer", code, 200)
	code, _ = h.do("GET", "/v0/status?depositAddress=x", nil)
	eq(t, "status without key", code, 401)
	code, _ = h.do("POST", "/v0/deposit/submit", obj{"txHash": "x", "depositAddress": "y"})
	eq(t, "submit without key", code, 401)
	code, _ = h.do("GET", "/v0/tokens", nil)
	eq(t, "tokens are public", code, 200)
	code, _ = h.do("GET", "/healthz", nil)
	eq(t, "health is public", code, 200)
}

func TestAffiliateAndAllowLists(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Affiliate, c.AffiliateBps = "ct", 30
		c.AllowedOrigins = []string{"BTC.BTC"}
		c.AllowedDestinations = []string{"nep141:ltc.omft.near", "ETH.ETH"}
	})
	q := h.quote(nil)
	minOut := (int64(5050000)*1125*998/1000*9970/10000 - 600000) * 99 / 100
	eq(t, "default affiliate in memo", h.fake.LastMemo, fmt.Sprintf("REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qrecipient/bc1qrefund:%d/1/0:ct:30", minOut+600000))
	eq(t, "minAmountOut net of the affiliate fee", q.str("quote.minAmountOut"), minOut)

	// appFees map onto the affiliate fee when an affiliate is configured.
	h.quote(obj{"appFees": []obj{{"recipient": "a.near", "fee": 40}, {"recipient": "b.near", "fee": 35}}})
	if !strings.HasSuffix(h.fake.LastMemo, ":ct:75") {
		t.Errorf("memo = %q", h.fake.LastMemo)
	}

	code, resp := h.do("POST", "/v0/quote", h.request(obj{"originAsset": "LTC.LTC", "destinationAsset": "ETH.ETH", "recipient": "0xr", "refundTo": "ltc1qr", "amount": "500000000"}))
	eq(t, "origin not allow-listed", code, 400)
	if !strings.Contains(resp.str("message"), "not enabled as originAsset") {
		t.Errorf("message = %q", resp.str("message"))
	}
	code, _ = h.do("POST", "/v0/quote", h.request(obj{"destinationAsset": "DOGE.DOGE", "recipient": "Dx"}))
	eq(t, "destination not allow-listed", code, 400)

	_, resp = h.do("GET", "/v0/tokens", nil)
	var ids []string
	for _, v := range resp["list"].([]any) {
		ids = append(ids, v.(map[string]any)["assetId"].(string))
	}
	eq(t, "listed tokens", strings.Join(ids, ","), "nep141:btc.omft.near,nep141:eth.omft.near,nep141:ltc.omft.near")
}

func TestOptions(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.IncludeDepositMemo, c.OneClickAssetIDs, c.StreamingInterval = false, false, 0
	})
	q := h.quote(obj{"originAsset": "BTC.BTC", "destinationAsset": "LTC.LTC"})
	if q.at("quote.depositMemo") != nil {
		t.Error("depositMemo should be omitted")
	}
	if strings.Contains(h.fake.LastMemo, "/1/0") {
		t.Errorf("streaming disabled but memo = %q", h.fake.LastMemo)
	}
	_, resp := h.do("GET", "/v0/tokens", nil)
	eq(t, "thorchain ids", resp["list"].([]any)[0].(map[string]any)["assetId"], "BTC.BTC")
	// Without a memo the swap is still reachable by address while it is the only one.
	code, _ := h.do("GET", "/v0/status?depositAddress="+btcVault, nil)
	eq(t, "status", code, 200)
}

// THORChain is the authority on which transaction consumed a reference. If the
// memo it echoes back differs textually from the registered one, the swap is
// still this swap.
func TestOwnSwapRecognisedByReferenceUse(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDepositWithMemo(hashA, "BTC.BTC", 5050000, "bc1qcustomer", "=:LTC.LTC:LTC1QRECIPIENT/bc1qrefund:1/1/0")
	h.fake.MarkUsed("BTC.BTC", "50000", hashA)
	h.fake.SettleSwap(hashA, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB, 0, "")
	h.tick()
	st := h.wantStatus(q, "SUCCESS")
	eq(t, "amountOut", st.str("swapDetails.amountOut"), ltcOut(5050000))
}

func TestBitcoinCashPrefixIsStripped(t *testing.T) {
	h := newHarness(t)
	h.quote(obj{"recipient": "bitcoincash:qqrecipient", "refundTo": "bitcoincash:qqrefund"})
	if !strings.Contains(h.fake.LastMemo, ":qqrecipient/qqrefund:") {
		t.Errorf("memo = %q", h.fake.LastMemo)
	}
}

// The monitor was down (or THORChain unreachable) from before the payment
// until long after the reference expired. The payment must still be found.
func TestPaidSwapFoundAfterLongDowntime(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	if !h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("deposit did not match")
	}
	h.fake.SettleSwap(hashA, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB, 0, "")
	h.advance(9 * time.Hour)
	h.fake.Advance(5400)
	h.tick()
	h.wantStatus(q, "SUCCESS")
}

// A wrong-amount payment is refunded, then the customer pays correctly while
// the reference is still live. The refund must not be the last word.
func TestWrongAmountThenCorrectAmount(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDeposit(hashA, "BTC.BTC", 5000000, "bc1qcustomer")
	h.do("POST", "/v0/deposit/submit", obj{"txHash": hashA, "depositAddress": btcVault, "memo": q.str("quote.depositMemo")})
	h.fake.SettleRefund(hashA, 4999000, hashB, "")
	h.tick()
	h.wantStatus(q, "REFUNDED")
	if active, _ := h.db.Active(t.Context()); len(active) != 1 {
		t.Fatal("the swap must stay open while its reference can still be paid")
	}

	if !h.fake.ObserveDeposit(hashC, "BTC.BTC", 5050000, "bc1qcustomer") {
		t.Fatal("deposit did not match")
	}
	h.fake.SettleSwap(hashC, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB+"AA", 0, "")
	h.tick()
	st := h.wantStatus(q, "SUCCESS")
	eq(t, "deposit tx", st.str("swapDetails.originChainTxHashes.0.hash"), strings.ToLower(hashC))
	if st.at("swapDetails.refundReason") != nil {
		t.Error("the earlier refund must not leak into the successful swap")
	}
	if active, _ := h.db.Active(t.Context()); len(active) != 0 {
		t.Fatal("a reference-matched outcome is final")
	}
}

// A client attaches an unrelated vault transaction to somebody's swap before
// the customer pays. The real payment still wins.
func TestUnrelatedSubmissionCannotHideThePayment(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.ObserveDepositWithMemo(hashA, "BTC.BTC", 777777, "bc1qstranger", "=:ETH.ETH:0xsomeoneelse")
	h.fake.SettleSwap(hashA, "ETH.ETH", 1000000, "0xsomeoneelse", hashB, 0, "")
	_, st := h.do("POST", "/v0/deposit/submit", obj{"txHash": hashA, "depositAddress": btcVault, "memo": "50000"})
	eq(t, "status after the bogus submission", st.str("status"), "FAILED")

	h.fake.ObserveDeposit(hashC, "BTC.BTC", 5050000, "bc1qcustomer")
	h.fake.SettleSwap(hashC, "LTC.LTC", ltcOut(5050000), "ltc1qrecipient", hashB+"AA", 0, "")
	h.tick()
	st = h.wantStatus(q, "SUCCESS")
	eq(t, "amountOut", st.str("swapDetails.amountOut"), ltcOut(5050000))

	// A transaction sent somewhere other than the quote's address is not followed at all.
	q2 := h.quote(nil)
	h.fake.Lock(func() { h.fake.Vaults["BTC"] = "bc1qsomeothervault" })
	h.fake.ObserveDepositWithMemo(hashA+"", "BTC.BTC", 1, "x", "")
	h.fake.ObserveDepositWithMemo("D4"+hashA[2:], "BTC.BTC", 5000000, "bc1qstranger", "")
	h.fake.Lock(func() { h.fake.Vaults["BTC"] = btcVault })
	h.do("POST", "/v0/deposit/submit", obj{"txHash": "D4" + hashA[2:], "depositAddress": btcVault, "memo": q2.str("quote.depositMemo")})
	h.tick()
	h.wantStatus(q2, "PENDING_DEPOSIT")
}

// A same-amount refund seen while the reference is still live proves nothing.
func TestLateScanIgnoresLiveReferences(t *testing.T) {
	h := newHarness(t)
	q := h.quote(nil)
	h.fake.Lock(func() { h.fake.MemolessHalt = true })
	h.fake.ObserveDeposit(hashA, "BTC.BTC", 5050000, "bc1qcustomer")
	h.fake.SettleRefund(hashA, 5049000, hashB, "memoless halted")
	h.fake.Lock(func() { h.fake.MemolessHalt = false })
	h.advance(2 * time.Minute)
	h.tick()
	h.wantStatus(q, "PENDING_DEPOSIT")
}

func TestOversizedAmount(t *testing.T) {
	h := newHarness(t)
	code, _ := h.do("POST", "/v0/quote", h.request(obj{"dry": true, "swapType": "EXACT_OUTPUT", "amount": strings.Repeat("9", 400)}))
	eq(t, "status", code, 400)
}
