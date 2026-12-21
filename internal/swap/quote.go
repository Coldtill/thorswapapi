package swap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/coldtill/thorswapapi/internal/assets"
	"github.com/coldtill/thorswapapi/internal/memoless"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/thornode"
)

const (
	swapExactInput  = "EXACT_INPUT"
	swapExactOutput = "EXACT_OUTPUT"
	swapFlexInput   = "FLEX_INPUT"
	swapAnyInput    = "ANY_INPUT"

	// THORChain rejects deposit memos longer than this (constants.MaxMemoSize).
	maxMemoSize = 250
	// A prediction older than this says little about the next reference.
	refHintMaxAge = 30 * time.Minute
)

var bps = big.NewInt(10000)

// parsedRequest is a validated QuoteRequest.
type parsedRequest struct {
	raw         json.RawMessage
	dry         bool
	exactOutput bool
	slippageBps int64
	amount      *big.Int
	deadline    time.Time
	recipient   string
	refundTo    string
	referral    string
	appFeeBps   int64
	origin      string
	destination string
}

func parseRequest(body []byte) (*parsedRequest, *Error) {
	var req QuoteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, badRequest("request body is not valid JSON: %v", err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		return nil, badRequest("request body is not valid JSON")
	}
	p := &parsedRequest{raw: compact.Bytes()}

	var missing []string
	need := func(name string, present bool) {
		if !present {
			missing = append(missing, name)
		}
	}
	need("dry", req.Dry != nil)
	need("swapType", req.SwapType != "")
	need("slippageTolerance", req.SlippageTolerance != nil)
	need("originAsset", req.OriginAsset != "")
	need("depositType", req.DepositType != "")
	need("destinationAsset", req.DestinationAsset != "")
	need("amount", req.Amount != "")
	need("refundTo", req.RefundTo != "")
	need("refundType", req.RefundType != "")
	need("recipient", req.Recipient != "")
	need("recipientType", req.RecipientType != "")
	need("deadline", req.Deadline != "")
	if len(missing) > 0 {
		return nil, badRequest("missing required field(s): %s", strings.Join(missing, ", "))
	}
	p.dry = *req.Dry

	switch req.SwapType {
	case swapExactInput, swapFlexInput:
		// FLEX_INPUT accepts any amount on 1Click. A memo-less deposit is
		// identified by its exact amount, so it is handled like EXACT_INPUT.
	case swapExactOutput:
		p.exactOutput = true
	case swapAnyInput:
		return nil, badRequest("swapType ANY_INPUT is not supported")
	default:
		return nil, badRequest("swapType must be one of EXACT_INPUT, EXACT_OUTPUT, FLEX_INPUT")
	}
	if req.DepositType != "ORIGIN_CHAIN" {
		return nil, badRequest("depositType %s is not supported: only ORIGIN_CHAIN deposits exist on THORChain", req.DepositType)
	}
	if req.RefundType != "ORIGIN_CHAIN" {
		return nil, badRequest("refundType %s is not supported: refunds are always paid on the origin chain", req.RefundType)
	}
	if req.RecipientType != "DESTINATION_CHAIN" {
		return nil, badRequest("recipientType %s is not supported: output is always paid on the destination chain", req.RecipientType)
	}
	if req.DepositMode != "" && req.DepositMode != "SIMPLE" && req.DepositMode != "MEMO" {
		return nil, badRequest("depositMode must be SIMPLE or MEMO")
	}

	slip := *req.SlippageTolerance
	if math.IsNaN(slip) || slip < 0 || slip > 5000 {
		return nil, badRequest("slippageTolerance must be between 0 and 5000 basis points")
	}
	p.slippageBps = int64(math.Round(slip))

	amount, ok := new(big.Int).SetString(req.Amount, 10)
	if !ok || amount.Sign() <= 0 || len(req.Amount) > 60 {
		return nil, badRequest("amount must be a positive integer string in the asset's smallest unit")
	}
	p.amount = amount

	deadline, err := time.Parse(time.RFC3339, req.Deadline)
	if err != nil {
		return nil, badRequest("deadline must be an ISO 8601 timestamp such as 2026-01-02T15:04:05Z")
	}
	p.deadline = deadline

	// Bitcoin Cash addresses are often written with their URI prefix, whose
	// colon would break the memo; THORChain takes the bare address.
	req.Recipient = strings.TrimPrefix(req.Recipient, "bitcoincash:")
	req.RefundTo = strings.TrimPrefix(req.RefundTo, "bitcoincash:")
	for name, v := range map[string]string{"recipient": req.Recipient, "refundTo": req.RefundTo} {
		// Addresses end up inside a colon- and slash-delimited memo.
		if strings.ContainsAny(v, ":/ \t\r\n") || len(v) > 128 {
			return nil, badRequest("%s is not a valid address", name)
		}
	}
	p.recipient, p.refundTo, p.referral = req.Recipient, req.RefundTo, req.Referral
	p.origin, p.destination = req.OriginAsset, req.DestinationAsset

	for _, f := range req.AppFees {
		if math.IsNaN(f.Fee) || f.Fee < 0 || f.Fee > 1000 {
			return nil, badRequest("appFees entries must be between 0 and 1000 basis points")
		}
		p.appFeeBps += int64(math.Round(f.Fee))
	}
	return p, nil
}

// pricing is a THORNode quote for a concrete payable amount.
type pricing struct {
	quote    *thornode.Quote
	expected *big.Int // output after all fees, 1e8 units
	outFee   *big.Int // outbound fee, 1e8 units of the destination asset
}

// quoteCtx carries everything resolved for one quote request.
type quoteCtx struct {
	*parsedRequest
	snap         *Snapshot
	origin       *assets.Asset
	dest         *assets.Asset
	inbound      thornode.InboundAddress
	scheme       memoless.Scheme
	affiliate    string
	affiliateBps int
}

func (s *Service) price(ctx context.Context, qc *quoteCtx, payable *big.Int) (*pricing, error) {
	amount := qc.origin.ToThor(payable)
	q, err := s.tn.QuoteSwap(ctx, thornode.QuoteParams{
		FromAsset: qc.origin.Thor, ToAsset: qc.dest.Thor, Amount: amount.String(), Destination: qc.recipient,
		StreamingInterval: s.cfg.StreamingInterval, StreamingQuantity: s.cfg.StreamingQuantity,
		Affiliate: qc.affiliate, AffiliateBps: qc.affiliateBps,
	})
	if err != nil {
		var api *thornode.APIError
		if errors.As(err, &api) && !thornode.IsUpstream(err) {
			low := strings.ToLower(api.Message)
			if strings.Contains(low, "halted") || strings.Contains(low, "paused") {
				return nil, unavailable("THORChain cannot process this swap right now: %s", api.Message)
			}
			return nil, badRequest("THORChain rejected the quote: %s", api.Message)
		}
		return nil, upstreamError(err)
	}
	p := &pricing{quote: q, expected: parseBig(q.ExpectedAmountOut), outFee: parseBig(q.Fees.Outbound)}
	if p.expected.Sign() <= 0 {
		return nil, badRequest("amount is too small: the swap output would not cover THORChain's fees")
	}
	if min := parseBig(q.RecommendedMinAmountIn); amount.Cmp(min) < 0 {
		return nil, badRequest("amount is below THORChain's minimum for this pair: send at least %s %s",
			qc.origin.Format(qc.origin.FromThor(min)), qc.origin.Symbol)
	}
	return p, nil
}

// solveInput finds the smallest input, in native units, whose expected output
// reaches target (1e8 units). THORChain has no exact-output swaps, so the
// input is found by re-quoting.
func (s *Service) solveInput(ctx context.Context, qc *quoteCtx, target *big.Int) (*big.Int, error) {
	if qc.origin.PriceUSD <= 0 || qc.dest.PriceUSD <= 0 {
		return nil, unavailable("no price available to size an EXACT_OUTPUT swap for this pair")
	}
	t, _ := new(big.Float).SetInt(target).Float64()
	guess, _ := big.NewFloat(t * qc.dest.PriceUSD / qc.origin.PriceUSD * 1.01).Int(nil)
	in := qc.origin.FromThor(guess.Add(guess, big.NewInt(1)))
	var lastErr error
	for i := 0; i < 6; i++ {
		p, err := s.price(ctx, qc, in)
		if err != nil {
			var e *Error
			// Too small to quote at all: grow and retry a few times.
			if errors.As(err, &e) && e.Status == 400 && i < 4 {
				lastErr = err
				in = new(big.Int).Mul(in, big.NewInt(2))
				continue
			}
			return nil, err
		}
		// Accept an input that reaches the target without overshooting by more than 0.3%.
		ceiling := new(big.Int).Div(new(big.Int).Mul(target, big.NewInt(10030)), bps)
		if p.expected.Cmp(target) >= 0 && p.expected.Cmp(ceiling) <= 0 {
			return in, nil
		}
		// Scale proportionally, leaning 0.05% high so fixed fees do not leave us short.
		next := new(big.Int).Mul(in, target)
		next.Mul(next, big.NewInt(10005))
		next.Div(next, new(big.Int).Mul(p.expected, bps))
		in = next.Add(next, big.NewInt(1))
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, unavailable("could not size the input for the requested output; try again")
}

// predictRef guesses the reference THORChain will assign next for the origin
// asset. The guess only has to be close: see the registration loop in Quote.
func (s *Service) predictRef(ctx context.Context, qc *quoteCtx) int64 {
	s.mu.Lock()
	hint, ok := s.lastRefs[qc.origin.Thor]
	s.mu.Unlock()
	if !ok {
		if ref, at, err := s.db.LastReference(ctx, qc.origin.Thor); err == nil && ref != "" {
			if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
				hint, ok = refHint{ref: n, at: at}, true
			}
		}
	}
	if ok && s.now().Sub(hint.at) < refHintMaxAge && hint.ref > 0 && hint.ref < qc.scheme.Modulus {
		return qc.scheme.Next(hint.ref)
	}
	// EXACT_OUTPUT limits do not depend on the payable amount, so any guess works.
	if !qc.exactOutput {
		if last, found := s.locateCounter(ctx, qc.origin.Thor, qc.scheme); found {
			s.rememberRef(qc.origin.Thor, last)
			return qc.scheme.Next(last)
		}
	}
	// No idea where the counter is: the middle minimises the worst-case miss.
	return qc.scheme.Modulus / 2
}

// locateCounter finds the reference THORChain assigned most recently for an
// asset, without spending anything. References are handed out in order around
// a ring and each slot keeps the height of its last registration, so walking
// up from slot 1 the heights never fall below slot 1's until the counter is
// passed: beyond it slots are either unused or left over from the previous
// lap. That makes the counter's position a binary search. It returns 0 when
// nothing was ever registered.
func (s *Service) locateCounter(ctx context.Context, asset string, scheme memoless.Scheme) (int64, bool) {
	first, err := s.tn.MemoByReference(ctx, asset, "1")
	if thornode.IsNotFound(err) {
		return 0, true
	}
	if err != nil {
		return 0, false
	}
	base := first.HeightInt()
	lo, hi := int64(1), scheme.Modulus-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		rm, err := s.tn.MemoByReference(ctx, asset, strconv.FormatInt(mid, 10))
		switch {
		case err == nil && rm.HeightInt() >= base:
			lo = mid
		case err == nil || thornode.IsNotFound(err):
			hi = mid - 1
		default:
			return 0, false
		}
	}
	return lo, true
}

func (s *Service) rememberRef(asset string, ref int64) {
	s.mu.Lock()
	s.lastRefs[asset] = refHint{ref: ref, at: s.now()}
	s.mu.Unlock()
}

// limits derives the price protection for a quote: the minimum the recipient
// should receive, and the limit to put in the memo. THORChain compares the
// memo limit with the swap output before the outbound fee is deducted, while
// expected_amount_out is after it, so the fee is added back.
func (qc *quoteCtx) limits(p *pricing, target *big.Int) (minOut, memoLimit *big.Int) {
	if qc.exactOutput {
		minOut = new(big.Int).Set(target)
	} else {
		minOut = new(big.Int).Mul(p.expected, big.NewInt(10000-qc.slippageBps))
		minOut.Div(minOut, bps)
	}
	if minOut.Sign() <= 0 {
		minOut = big.NewInt(1)
	}
	return minOut, new(big.Int).Add(minOut, p.outFee)
}

func (s *Service) buildMemo(qc *quoteCtx, memoLimit *big.Int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "=:%s:%s/%s:%s", qc.dest.Thor, qc.recipient, qc.refundTo, memoLimit)
	if s.cfg.StreamingInterval > 0 {
		fmt.Fprintf(&sb, "/%d/%d", s.cfg.StreamingInterval, s.cfg.StreamingQuantity)
	}
	if qc.affiliate != "" {
		fmt.Fprintf(&sb, ":%s:%d", qc.affiliate, qc.affiliateBps)
	}
	return sb.String()
}

// checkRefundAddress asks THORNode whether refundTo is payable on the origin
// chain by quoting a swap that would pay out to it. Only a clear rejection of
// the address fails the quote; anything else is inconclusive and ignored.
func (s *Service) checkRefundAddress(ctx context.Context, qc *quoteCtx) *Error {
	_, err := s.tn.QuoteSwap(ctx, thornode.QuoteParams{
		FromAsset: assets.RuneAsset, ToAsset: qc.origin.Thor, Amount: "100000000000", Destination: qc.refundTo,
	})
	var api *thornode.APIError
	if errors.As(err, &api) && !thornode.IsUpstream(err) && strings.Contains(strings.ToLower(api.Message), "address") {
		return badRequest("refundTo is not a valid %s address: %s", qc.origin.Chain, api.Message)
	}
	return nil
}

// Quote handles POST /v0/quote.
func (s *Service) Quote(ctx context.Context, body []byte) (*QuoteResponse, error) {
	req, perr := parseRequest(body)
	if perr != nil {
		return nil, perr
	}
	snap, err := s.state.get(ctx)
	if err != nil {
		return nil, upstreamError(err)
	}
	qc := &quoteCtx{parsedRequest: req, snap: snap, affiliate: s.cfg.Affiliate, affiliateBps: s.cfg.AffiliateBps}

	var ok bool
	if qc.origin, ok = snap.Registry.Lookup(req.origin); !ok {
		return nil, badRequest("originAsset %s is not supported", req.origin)
	}
	if qc.dest, ok = snap.Registry.Lookup(req.destination); !ok {
		return nil, badRequest("destinationAsset %s is not supported", req.destination)
	}
	if qc.origin == qc.dest {
		return nil, badRequest("originAsset and destinationAsset must differ")
	}
	if e := s.originAllowed(qc.origin); e != nil {
		return nil, e
	}
	if e := s.destinationAllowed(qc.dest); e != nil {
		return nil, e
	}
	if req.appFeeBps > 0 {
		// 1Click pays appFees to NEAR Intents accounts. The only fee THORChain
		// can collect is its affiliate fee, paid to the configured affiliate.
		if s.cfg.Affiliate == "" {
			return nil, badRequest("appFees are not supported on this instance: no THORChain affiliate is configured to receive them")
		}
		if req.appFeeBps > 1000 {
			return nil, badRequest("appFees add up to more than THORChain's 1000 basis point affiliate limit")
		}
		qc.affiliateBps = int(req.appFeeBps)
	}

	if qc.inbound, ok = snap.Inbound[qc.origin.Chain]; !ok || qc.inbound.Address == "" {
		return nil, unavailable("THORChain has no vault address for %s right now", qc.origin.Chain)
	}
	if qc.inbound.Halted || qc.inbound.GlobalTradingPaused || qc.inbound.ChainTradingPaused {
		return nil, unavailable("%s deposits are halted on THORChain right now", qc.origin.Chain)
	}
	if out, ok := snap.Inbound[qc.dest.Chain]; ok && (out.Halted || out.ChainTradingPaused) {
		return nil, unavailable("%s is halted on THORChain right now", qc.dest.Chain)
	}
	if snap.RefTTLBlocks <= 0 || snap.MaxRef <= 0 {
		return nil, unavailable("memo-less deposits are not enabled on this THORChain network")
	}
	if qc.scheme, err = memoless.NewScheme(qc.origin.Decimals, qc.origin.RefDecimals, snap.MaxRef); err != nil {
		return nil, unavailable("cannot encode references for %s: %v", qc.origin.Thor, err)
	}

	now := s.now()
	if !req.dry {
		if s.wallet == nil {
			return nil, unavailable("this instance has no THORChain wallet configured, so it can only answer dry quotes")
		}
		if snap.MemolessHalted {
			return nil, unavailable("memo-less deposits are halted on THORChain right now")
		}
		if req.deadline.Before(now.Add(s.cfg.MinDeadlineWindow)) {
			return nil, badRequest("deadline must be at least %s in the future", s.cfg.MinDeadlineWindow)
		}
		if snap.ReferenceLifetime()-s.cfg.DeadlineMargin < s.cfg.MinDeadlineWindow {
			return nil, unavailable("THORChain's reference lifetime (%s) is too short to issue deposit quotes", snap.ReferenceLifetime())
		}
	}

	// Work out the amount the customer is asked for before any reference is
	// embedded, and which way it may be rounded.
	var (
		requested = req.amount // native units of the origin asset
		minIn     *big.Int     // EXACT_OUTPUT: input needed at the current price
		target    *big.Int     // EXACT_OUTPUT: required output, 1e8 units
		rounding  = memoless.Nearest
	)
	if req.exactOutput {
		target = qc.dest.ToThor(req.amount)
		if qc.dest.FromThor(target).Cmp(req.amount) < 0 {
			target.Add(target, big.NewInt(1)) // never round the promised output down
		}
		if minIn, err = s.solveInput(ctx, qc, target); err != nil {
			return nil, err
		}
		// Like 1Click, ask for the slippage tolerance on top so the swap still
		// reaches the exact output if the price moves. THORChain converts the
		// whole deposit, so any unused buffer arrives as extra output.
		requested = new(big.Int).Mul(minIn, big.NewInt(10000+req.slippageBps))
		requested.Div(requested, bps)
		rounding = memoless.Up
	}

	// Embedding the reference moves the amount by up to one granule (half of
	// one when rounding to nearest). Refuse amounts where that is material.
	worst := qc.scheme.Granularity()
	if rounding == memoless.Nearest {
		worst.Rsh(worst, 1)
	}
	if new(big.Int).Mul(worst, bps).Cmp(new(big.Int).Mul(requested, big.NewInt(int64(s.cfg.MaxAmountDeviationBps)))) > 0 {
		min := new(big.Int).Mul(worst, bps)
		min.Div(min, big.NewInt(int64(s.cfg.MaxAmountDeviationBps)))
		return nil, badRequest("amount is too small for a memo-less %s deposit: the payable amount is adjusted by up to %s %s to carry the swap reference, more than the %s%% this instance allows; the minimum is %s %s",
			qc.origin.Thor, qc.origin.Format(worst), qc.origin.Symbol,
			strconv.FormatFloat(float64(s.cfg.MaxAmountDeviationBps)/100, 'f', -1, 64),
			qc.origin.Format(min), qc.origin.Symbol)
	}

	resp := &QuoteResponse{CorrelationID: newUUID(), Timestamp: now.UTC().Format(timeLayout), QuoteRequest: req.raw}

	if req.dry {
		p, err := s.price(ctx, qc, requested)
		if err != nil {
			return nil, err
		}
		minOut, _ := qc.limits(p, target)
		resp.Quote = s.buildQuote(qc, requested, minIn, p, minOut)
		s.sign(resp)
		return resp, nil
	}

	if e := s.checkRefundAddress(ctx, qc); e != nil {
		return nil, e
	}

	// Register the swap memo. The reference THORChain assigns decides the
	// final payable amount, but the price limit has to be fixed inside the
	// memo beforehand. So: predict the reference, price that amount, register,
	// and accept the result if the real amount is close enough to the
	// prediction for the limit to still be right. Otherwise register again,
	// now knowing exactly where the counter is.
	var (
		payable *big.Int
		p       *pricing
		minOut  *big.Int
		memo    string
		rm      *thornode.ReferenceMemo
	)
	predicted := s.predictRef(ctx, qc)
	for attempt := 1; ; attempt++ {
		predictedPayable, err := qc.scheme.Encode(requested, predicted, rounding)
		if err != nil {
			return nil, unavailable("cannot encode reference: %v", err)
		}
		if p, err = s.price(ctx, qc, predictedPayable); err != nil {
			return nil, err
		}
		var memoLimit *big.Int
		minOut, memoLimit = qc.limits(p, target)
		memo = s.buildMemo(qc, memoLimit)
		if n := len("REFERENCE:" + qc.origin.Thor + ":" + memo); n > maxMemoSize {
			return nil, badRequest("recipient and refundTo are too long together: the swap instruction would be %d bytes, THORChain allows %d", n, maxMemoSize)
		}
		rm, err = s.reg.register(ctx, qc.origin.Thor, memo, s.cfg.RegistrationWait)
		if err != nil {
			s.log.Error("reference registration failed", "asset", qc.origin.Thor, "error", err)
			if errors.Is(err, thornode.ErrAccountNotFound) {
				return nil, unavailable("the registration wallet %s has no RUNE; fund it to issue quotes", s.wallet.Address())
			}
			return nil, unavailable("could not register the swap with THORChain: %v", err)
		}
		ref := rm.ReferenceInt()
		s.rememberRef(qc.origin.Thor, ref)
		if payable, err = qc.scheme.Encode(requested, ref, rounding); err != nil {
			return nil, unavailable("THORChain assigned an unusable reference %q", rm.Reference)
		}
		// For EXACT_OUTPUT the limit is the requested output itself, so it does
		// not depend on the payable amount and any reference will do.
		drift := new(big.Int).Abs(new(big.Int).Sub(payable, predictedPayable))
		priced := req.exactOutput || new(big.Int).Mul(drift, bps).Cmp(new(big.Int).Mul(payable, big.NewInt(int64(s.cfg.MaxLimitDriftBps)))) <= 0
		// Another asset on the same vault address (EVM chains share one) may
		// hold an open swap with this very reference; the two would be
		// indistinguishable by depositAddress and depositMemo.
		clash := s.referenceClash(ctx, qc.inbound.Address, rm.Reference)
		if priced && (!clash || attempt >= s.cfg.MaxRegistrations) {
			break
		}
		s.log.Info("reference unusable, registering again", "clash", clash,
			"asset", qc.origin.Thor, "predicted", predicted, "assigned", ref, "attempt", attempt, "abandoned_registration", rm.RegistrationHash)
		if attempt >= s.cfg.MaxRegistrations {
			return nil, unavailable("could not obtain a usable swap reference from THORChain after %d attempts; try again", attempt)
		}
		predicted = qc.scheme.Next(ref)
	}

	// Show the expected output for the amount that will really be paid. The
	// registered limit stays as it is; it was priced within the drift bound.
	if fresh, err := s.price(ctx, qc, payable); err == nil {
		p = fresh
	}

	// The reference dies after MemolessTxnTTL blocks. The deposit has to be
	// confirmed and observed before that, so stop well short of it.
	refExpires := now.Add(snap.ReferenceLifetime())
	latest := refExpires.Add(-s.cfg.DeadlineMargin - time.Duration(p.quote.InboundConfirmationSeconds)*time.Second)
	deadline := req.deadline
	if deadline.After(latest) {
		deadline = latest
	}

	resp.Quote = s.buildQuote(qc, payable, minIn, p, minOut)
	resp.Quote.DepositAddress = qc.inbound.Address
	if s.cfg.IncludeDepositMemo {
		resp.Quote.DepositMemo = "r:" + rm.Reference
	}
	resp.Quote.Deadline = deadline.UTC().Format(timeLayout)
	resp.Quote.TimeWhenInactive = resp.Quote.Deadline
	s.sign(resp)

	encoded, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	details, _ := json.Marshal(emptyDetails())
	rec := &store.Swap{
		ID: resp.CorrelationID, CreatedAt: now, UpdatedAt: now,
		OriginAsset: qc.origin.Thor, DestAsset: qc.dest.Thor, Recipient: req.recipient, RefundTo: req.refundTo,
		DepositAddress: qc.inbound.Address, Reference: rm.Reference, Memo: memo,
		RegistrationHash: rm.RegistrationHash, RegistrationHeight: rm.HeightInt(),
		ReferenceExpiresAt: refExpires, Deadline: deadline,
		AmountIn: payable.String(), AmountInThor: qc.origin.ToThor(payable).String(),
		AmountOut: resp.Quote.AmountOut, MinAmountOut: resp.Quote.MinAmountOut,
		QuoteResponse: string(encoded), Status: store.StatusPendingDeposit, Details: string(details),
	}
	if err := s.db.Insert(ctx, rec); err != nil {
		s.log.Error("storing swap failed", "error", err, "registration", rm.RegistrationHash)
		return nil, &Error{Status: 500, Message: "could not store the quote"}
	}
	s.log.Info("quote issued", "id", rec.ID, "pair", rec.OriginAsset+"->"+rec.DestAsset, "reference", rec.Reference,
		"amount_in", resp.Quote.AmountInFormatted, "deposit_address", rec.DepositAddress, "registration", rec.RegistrationHash)
	return resp, nil
}

func (s *Service) referenceClash(ctx context.Context, address, reference string) bool {
	list, err := s.db.ByDeposit(ctx, address, reference, 20)
	if err != nil {
		return false
	}
	for _, w := range list {
		if !w.Terminal {
			return true
		}
	}
	return false
}

func (s *Service) buildQuote(qc *quoteCtx, payable, minIn *big.Int, p *pricing, minOut *big.Int) Quote {
	out := qc.dest.FromThor(p.expected)
	minOutNative := qc.dest.FromThor(minOut)
	if qc.exactOutput {
		minOutNative = qc.amount // exactly what was asked for, not its 1e8 rounding
	}
	if minIn == nil {
		minIn = payable
	}
	estimate := p.quote.TotalSwapSeconds - p.quote.InboundConfirmationSeconds
	if floor := int64(qc.snap.BlockTime / time.Second); estimate < floor {
		estimate = floor
	}
	return Quote{
		AmountIn:           payable.String(),
		AmountInFormatted:  qc.origin.Format(payable),
		AmountInUsd:        qc.origin.USD(payable),
		MinAmountIn:        minIn.String(),
		AmountOut:          out.String(),
		AmountOutFormatted: qc.dest.Format(out),
		AmountOutUsd:       qc.dest.USD(out),
		MinAmountOut:       minOutNative.String(),
		TimeEstimate:       estimate,
		RefundFee:          qc.origin.FromThor(parseBig(qc.inbound.OutboundFee)).String(),
		WithdrawFee:        qc.dest.FromThor(p.outFee).String(),
	}
}
