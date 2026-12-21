package swap

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/coldtill/thorswapapi/internal/assets"
	"github.com/coldtill/thorswapapi/internal/midgard"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/thornode"
)

const (
	monitorWorkers   = 4
	lateScanInterval = time.Minute
	lateScanLimit    = 50
	// A deposit observed just before a reference expires is recorded against
	// it a little later; keep reading the reference for this many blocks.
	referenceExpirySlackBlocks = 200
)

// Run monitors open swaps until ctx is cancelled. It is safe to stop and
// restart at any point: all state lives in the database and every pass
// re-derives a swap's status from THORChain.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs one monitoring pass over all open swaps.
func (s *Service) Tick(ctx context.Context) {
	active, err := s.db.Active(ctx)
	if err != nil {
		s.log.Error("listing open swaps failed", "error", err)
		return
	}
	if len(active) == 0 {
		return
	}
	s.lateDepositScan(ctx, active)

	jobs := make(chan *store.Swap)
	var wg sync.WaitGroup
	for i := 0; i < monitorWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := range jobs {
				if _, err := s.reconcile(ctx, w.ID); err != nil && ctx.Err() == nil {
					s.log.Warn("reconciling swap failed", "id", w.ID, "error", err)
				}
			}
		}()
	}
	for _, w := range active {
		select {
		case jobs <- w:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
}

// reconcile brings one swap's stored state in line with THORChain and
// returns the updated record.
func (s *Service) reconcile(ctx context.Context, id string) (*store.Swap, error) {
	unlock := s.lockSwap(id)
	defer unlock()
	w, err := s.db.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if w.Terminal {
		return w, nil
	}
	before := *w
	now := s.now()
	snap, err := s.state.get(ctx)
	if err != nil {
		return w, err
	}

	// THORChain's record of which transaction consumed the reference is the
	// authority. It is consulted on every pass, whatever else is known: a
	// hash reported by a client or matched by amount is only a lead, and must
	// never hide the real payment.
	used, err := s.referenceUse(ctx, w)
	if err != nil {
		return w, err
	}
	if used != "" && used != w.DepositTxHash {
		w.DepositTxHash, w.Terminal, w.LastError = used, false, ""
	}
	if w.DepositTxHash == "" {
		if err := s.adoptSubmitted(ctx, w); err != nil {
			return w, err
		}
	}
	if w.DepositTxHash != "" {
		if err := s.trackDeposit(ctx, w, snap, used == w.DepositTxHash, now); err != nil {
			return w, err
		}
	} else {
		s.ageWithoutDeposit(w, snap, now)
	}

	if *w != before {
		w.UpdatedAt = now
		if err := s.db.UpdateProgress(ctx, w); err != nil {
			return w, err
		}
		if w.Status != before.Status {
			s.log.Info("swap status changed", "id", w.ID, "from", before.Status, "to", w.Status, "deposit_tx", w.DepositTxHash)
		}
	}
	if w.Terminal {
		s.forgetSwapLock(id)
	}
	return w, nil
}

// adoptSubmitted follows a hash reported by the client once THORChain has
// observed it. It may not match the reference (wrong amount, too late), in
// which case THORChain refunds it; following it is what lets the status say so.
func (s *Service) adoptSubmitted(ctx context.Context, w *store.Swap) error {
	if w.SubmittedTxHash == "" {
		return nil
	}
	st, err := s.tn.TxStatus(ctx, w.SubmittedTxHash)
	if err != nil || !st.Observed() {
		return err
	}
	bare := func(a string) string { return strings.TrimPrefix(strings.ToLower(a), "bitcoincash:") }
	if len(st.Tx.Coins) == 0 || st.Tx.Coins[0].Asset != w.OriginAsset || bare(st.Tx.ToAddress) != bare(w.DepositAddress) {
		w.LastError = "the submitted transaction is not a " + w.OriginAsset + " deposit to this quote's address"
		w.SubmittedTxHash = ""
		return nil
	}
	w.DepositTxHash = w.SubmittedTxHash
	return nil
}

// referenceUse returns the transaction THORChain recorded as having consumed
// this swap's reference, or "".
func (s *Service) referenceUse(ctx context.Context, w *store.Swap) (string, error) {
	rm, err := s.tn.MemoByReference(ctx, w.OriginAsset, w.Reference)
	if err != nil {
		if thornode.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	// A different registration hash means the slot was recycled for someone
	// else's memo: this swap's reference is gone.
	if rm.RegistrationHash != w.RegistrationHash || len(rm.UsedByTxs) == 0 {
		return "", nil
	}
	return assets.NormalizeHash(rm.UsedByTxs[0]), nil
}

// ageWithoutDeposit sets the status of a swap nobody has paid yet.
func (s *Service) ageWithoutDeposit(w *store.Swap, snap *Snapshot, now time.Time) {
	expired := snap.ReferenceExpired(w.RegistrationHeight)
	graceOver := expired && now.After(w.ReferenceExpiresAt.Add(s.cfg.LateDepositGrace))
	switch {
	case w.SubmittedTxHash != "" && !graceOver:
		// The client says it paid; keep waiting for THORChain to see it.
		w.Status = store.StatusKnownDepositTx
	case expired:
		// The reference can no longer execute. A payment made from now on is
		// returned by THORChain; keep watching for it until the grace ends.
		w.Status = store.StatusFailed
		if w.LastError == "" {
			w.LastError = "no deposit was received before the swap reference expired"
		}
		w.Terminal = graceOver
	default:
		w.Status = store.StatusPendingDeposit
	}
}

// outcome is what THORChain did with a deposit.
type outcome struct {
	done        bool
	deposited   *big.Int // 1e8 units
	swapped     *big.Int // output paid to the recipient, 1e8 units
	refunded    *big.Int // origin asset returned, 1e8 units
	outTxs      []thornode.Tx
	refundTxs   []thornode.Tx
	hasSwapOut  bool
	hasRefund   bool
	ownMemo     bool // consumed this swap's reference
	noOutbounds bool // finished without any outbound being scheduled
}

func isRefundTx(tx thornode.Tx) bool {
	return strings.HasPrefix(strings.ToUpper(tx.Memo), "REFUND:")
}

func sumCoins(tx thornode.Tx, asset string) *big.Int {
	total := new(big.Int)
	for _, c := range tx.Coins {
		if c.Asset == asset {
			total.Add(total, parseBig(c.Amount))
		}
	}
	return total
}

// deriveOutcome interprets THORNode's transaction status for a swap.
// matched says whether THORChain recorded the transaction against this
// swap's reference.
func deriveOutcome(w *store.Swap, st *thornode.TxStatus, matched bool) outcome {
	o := outcome{deposited: new(big.Int), swapped: new(big.Int), refunded: new(big.Int)}
	if !st.Observed() {
		return o
	}
	o.deposited = sumCoins(*st.Tx, w.OriginAsset)
	o.ownMemo = matched
	for _, tx := range st.OutTxs {
		if tx.ID == "" {
			continue
		}
		if isRefundTx(tx) {
			o.hasRefund = true
			o.refundTxs = append(o.refundTxs, tx)
			o.refunded.Add(o.refunded, sumCoins(tx, w.OriginAsset))
			continue
		}
		o.hasSwapOut = true
		o.outTxs = append(o.outTxs, tx)
		if o.ownMemo {
			o.swapped.Add(o.swapped, sumCoins(tx, w.DestAsset))
		}
	}
	stages := st.Stages
	settled := stages.InboundFinalised != nil && stages.InboundFinalised.Completed &&
		(stages.SwapStatus == nil || !stages.SwapStatus.Pending) &&
		(stages.SwapFinalised == nil || stages.SwapFinalised.Completed)
	sent := len(o.outTxs)+len(o.refundTxs) >= len(st.PlannedOutTxs) &&
		(stages.OutboundSigned == nil || stages.OutboundSigned.Completed)
	o.noOutbounds = settled && len(st.PlannedOutTxs) == 0 && len(st.OutTxs) == 0
	o.done = settled && sent && !o.noOutbounds
	return o
}

// trackDeposit follows a known inbound transaction to its conclusion.
func (s *Service) trackDeposit(ctx context.Context, w *store.Swap, snap *Snapshot, matched bool, now time.Time) error {
	st, err := s.tn.TxStatus(ctx, w.DepositTxHash)
	if err != nil {
		return err
	}
	o := deriveOutcome(w, st, matched)

	// Midgard adds the refund reason, and settles the rare case where
	// THORChain finishes a transaction without sending anything (an amount
	// too small to cover the outbound fee). It is optional.
	var actions []midgard.Action
	if o.done || o.noOutbounds {
		if actions, err = s.mg.ActionsByTx(ctx, w.DepositTxHash); err != nil {
			s.log.Debug("midgard lookup failed", "id", w.ID, "error", err)
			actions = nil
		}
	}
	reason := ""
	finishedInMidgard := len(actions) > 0
	for _, a := range actions {
		if a.Status != "success" {
			finishedInMidgard = false
		}
		if r := a.RefundReason(); r != "" {
			reason = r
		}
	}
	if o.noOutbounds && finishedInMidgard {
		o.done = true
		o.hasRefund = reason != ""
	}

	origin, okOrigin := snap.Registry.ByThor(w.OriginAsset)
	dest, okDest := snap.Registry.ByThor(w.DestAsset)

	d := emptyDetails()
	hash, link := assets.ExplorerURL(chainOf(w.OriginAsset), w.DepositTxHash)
	d.OriginChainTxHashes = append(d.OriginChainTxHashes, TransactionDetails{Hash: hash, ExplorerURL: link})
	if okOrigin && o.deposited.Sign() > 0 {
		native := origin.FromThor(o.deposited)
		d.DepositedAmount, d.DepositedAmountFormatted, d.DepositedAmountUsd = native.String(), origin.Format(native), origin.USD(native)
		d.AmountIn, d.AmountInFormatted, d.AmountInUsd = d.DepositedAmount, d.DepositedAmountFormatted, d.DepositedAmountUsd
	}
	for _, tx := range o.outTxs {
		if !o.ownMemo {
			break // outputs of someone else's instructions are not this swap's
		}
		hash, link := assets.ExplorerURL(tx.Chain, tx.ID)
		d.DestinationChainTxHashes = append(d.DestinationChainTxHashes, TransactionDetails{Hash: hash, ExplorerURL: link})
	}
	for _, tx := range o.refundTxs {
		hash, link := assets.ExplorerURL(tx.Chain, tx.ID)
		d.OriginChainTxHashes = append(d.OriginChainTxHashes, TransactionDetails{Hash: hash, ExplorerURL: link})
	}
	if okDest && o.swapped.Sign() > 0 {
		native := dest.FromThor(o.swapped)
		d.AmountOut, d.AmountOutFormatted, d.AmountOutUsd = native.String(), dest.Format(native), dest.USD(native)
		if quoted := parseBig(w.AmountOut); quoted.Sign() > 0 && o.deposited.String() == w.AmountInThor {
			slip := new(big.Int).Sub(quoted, native)
			slip.Mul(slip, bps).Div(slip, quoted)
			v := slip.Int64()
			d.Slippage = &v
		}
	}
	if okOrigin && (o.refunded.Sign() > 0 || (o.done && o.hasRefund)) {
		native := origin.FromThor(o.refunded)
		d.RefundedAmount, d.RefundedAmountFormatted, d.RefundedAmountUsd = native.String(), origin.Format(native), origin.USD(native)
	}

	switch {
	case !o.done:
		w.Status = store.StatusProcessing
	case !o.ownMemo && o.hasSwapOut:
		// The amount carried somebody else's live reference and THORChain
		// executed their instructions. Nothing was refunded.
		w.Status, w.Terminal = store.StatusFailed, true
		d.RefundReason = ReasonForeignReference
		w.LastError = "the deposit amount matched a different swap reference and was executed under it"
	case o.hasSwapOut:
		// Includes streaming swaps that were partly executed and partly refunded.
		w.Status, w.Terminal = store.StatusSuccess, true
		if o.hasRefund {
			d.RefundReason = firstNonEmpty(reason, "PARTIAL_SWAP")
		}
	case o.hasRefund:
		w.Status, w.Terminal = store.StatusRefunded, true
		d.RefundReason = reason
		if !o.ownMemo {
			d.RefundReason = firstNonEmpty(reason, ReasonUnmatchedDeposit)
		}
	default:
		// Finished with neither an output nor a refund.
		w.Status, w.Terminal = store.StatusFailed, true
		w.LastError = "THORChain finished the transaction without paying anything out"
	}
	if o.noOutbounds && !o.done && now.After(w.ReferenceExpiresAt.Add(s.cfg.LateDepositGrace)) {
		// Settled with nothing scheduled and no indexer to confirm it: stop waiting.
		w.Status, w.Terminal = store.StatusFailed, true
		w.LastError = "THORChain settled the transaction without scheduling a payout"
	}
	// A transaction that did not consume the reference says nothing final
	// about the swap while the reference can still be paid: the customer may
	// yet send the right amount. Keep watching until it has expired.
	if w.Terminal && !matched && !snap.ReferenceExpired(w.RegistrationHeight+referenceExpirySlackBlocks) {
		w.Terminal = false
	}
	if w.Terminal {
		w.SubmittedTxHash = ""
	}

	encoded, err := json.Marshal(d)
	if err != nil {
		return err
	}
	w.Details = string(encoded)
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func chainOf(asset string) string {
	chain, _, _ := strings.Cut(asset, ".")
	return chain
}

// lateDepositScan looks for deposits THORChain refunded without ever tying
// them to a reference: payments that arrived after the reference expired, or
// while memo-less processing was halted. Such a refund names no reference,
// but it does carry the exact amount the quote asked for, which is unique
// enough (it embeds the reference digits) to identify the swap.
func (s *Service) lateDepositScan(ctx context.Context, active []*store.Swap) {
	now := s.now()
	s.mu.Lock()
	due := now.Sub(s.lastLateScan) >= lateScanInterval
	if due {
		s.lastLateScan = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	snap, err := s.state.get(ctx)
	if err != nil {
		return
	}
	byAsset := map[string][]*store.Swap{}
	for _, w := range active {
		// Only once the reference is dead: before that a refund of the same
		// amount proves nothing, and the reference itself reports real payments.
		if w.DepositTxHash == "" && snap.ReferenceExpired(w.RegistrationHeight) {
			byAsset[w.OriginAsset] = append(byAsset[w.OriginAsset], w)
		}
	}
	for asset, swaps := range byAsset {
		refunds, err := s.mg.RecentRefunds(ctx, asset, lateScanLimit)
		if err != nil {
			s.log.Debug("midgard refund scan failed", "asset", asset, "error", err)
			continue
		}
		for _, a := range refunds {
			if len(a.In) == 0 || len(a.In[0].Coins) == 0 || a.In[0].TxID == "" {
				continue
			}
			in := a.In[0]
			for _, w := range swaps {
				if in.Coins[0].Asset != w.OriginAsset || in.Coins[0].Amount != w.AmountInThor || a.Time().Before(w.CreatedAt) {
					continue
				}
				hash := assets.NormalizeHash(in.TxID)
				if _, err := s.db.ByTxHash(ctx, hash); !errors.Is(err, store.ErrNotFound) {
					continue // already attached to a swap (or the lookup failed)
				}
				if err := s.attachDeposit(ctx, w.ID, hash); err != nil {
					s.log.Warn("attaching late deposit failed", "id", w.ID, "error", err)
				} else {
					s.log.Info("matched a refunded deposit by amount", "id", w.ID, "deposit_tx", hash)
				}
				break
			}
		}
	}
}

func (s *Service) attachDeposit(ctx context.Context, id, hash string) error {
	unlock := s.lockSwap(id)
	defer unlock()
	w, err := s.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if w.Terminal || w.DepositTxHash != "" {
		return nil
	}
	w.DepositTxHash, w.UpdatedAt = hash, s.now()
	return s.db.UpdateProgress(ctx, w)
}
