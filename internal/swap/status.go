package swap

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/coldtill/thorswapapi/internal/assets"
	"github.com/coldtill/thorswapapi/internal/store"
)

// Lookup identifies a swap. 1Click identifies swaps by deposit address (plus
// deposit memo where one was issued). THORChain vault addresses are shared by
// every quote on a chain, so the memo, which carries the swap reference, is
// what makes the lookup unambiguous. CorrelationID is an extension.
type Lookup struct {
	DepositAddress string
	DepositMemo    string
	CorrelationID  string
}

// normalizeReference accepts "r:00042", "R:42", "00042" and "42".
func normalizeReference(memo string, width int) string {
	m := strings.TrimSpace(memo)
	if len(m) >= 2 && (m[0] == 'r' || m[0] == 'R') && m[1] == ':' {
		m = m[2:]
	}
	n, err := strconv.ParseUint(m, 10, 63)
	if err != nil {
		return ""
	}
	s := strconv.FormatUint(n, 10)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

func (s *Service) find(ctx context.Context, l Lookup) (*store.Swap, error) {
	if l.CorrelationID != "" {
		w, err := s.db.Get(ctx, l.CorrelationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && l.DepositAddress != "" && !equalFold(w.DepositAddress, l.DepositAddress)) {
			return nil, notFound("no swap found for this correlationId")
		}
		return w, err
	}
	if l.DepositAddress == "" {
		return nil, badRequest("depositAddress is required")
	}
	if l.DepositMemo != "" {
		// References are zero-padded to a network-defined width; match against
		// whatever width the stored swaps for this address use.
		candidates, err := s.db.ByDeposit(ctx, l.DepositAddress, "", 1)
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			return nil, notFound("Deposit address not found")
		}
		ref := normalizeReference(l.DepositMemo, len(candidates[0].Reference))
		if ref == "" {
			return nil, badRequest("depositMemo is not a swap reference; pass the depositMemo returned with the quote")
		}
		// A reference is unique per asset, but one vault address serves every
		// asset of a chain and every EVM chain, and references are reused after
		// a full lap. Prefer the one open swap; never guess between several.
		list, err := s.db.ByDeposit(ctx, l.DepositAddress, ref, 20)
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, notFound("no swap found for this depositAddress and depositMemo")
		}
		var open []*store.Swap
		for _, w := range list {
			if !w.Terminal {
				open = append(open, w)
			}
		}
		switch {
		case len(open) == 1:
			return open[0], nil
		case len(open) > 1:
			return nil, badRequest("several open swaps share this depositAddress and depositMemo; select one with correlationId")
		}
		return list[0], nil
	}
	list, err := s.db.ByDeposit(ctx, l.DepositAddress, "", 2)
	if err != nil {
		return nil, err
	}
	switch len(list) {
	case 0:
		return nil, notFound("Deposit address not found")
	case 1:
		return list[0], nil
	}
	return nil, badRequest("several swaps share this deposit address (THORChain vault addresses are not unique per quote); pass the quote's depositMemo to select one")
}

func (s *Service) statusResponse(w *store.Swap) *StatusResponse {
	resp := &StatusResponse{
		CorrelationID: w.ID,
		QuoteResponse: json.RawMessage(w.QuoteResponse),
		Status:        w.Status,
		UpdatedAt:     w.UpdatedAt.UTC().Format(timeLayout),
		SwapDetails:   emptyDetails(),
	}
	if w.Details != "" {
		var d SwapDetails
		if err := json.Unmarshal([]byte(w.Details), &d); err == nil {
			resp.SwapDetails = d
		}
	}
	// Decoding can leave the required arrays nil; they must serialise as [].
	e := emptyDetails()
	if resp.SwapDetails.IntentHashes == nil {
		resp.SwapDetails.IntentHashes = e.IntentHashes
	}
	if resp.SwapDetails.NearTxHashes == nil {
		resp.SwapDetails.NearTxHashes = e.NearTxHashes
	}
	if resp.SwapDetails.OriginChainTxHashes == nil {
		resp.SwapDetails.OriginChainTxHashes = e.OriginChainTxHashes
	}
	if resp.SwapDetails.DestinationChainTxHashes == nil {
		resp.SwapDetails.DestinationChainTxHashes = e.DestinationChainTxHashes
	}
	return resp
}

// Status handles GET /v0/status. It answers from the database; the monitor
// keeps the stored state current.
func (s *Service) Status(ctx context.Context, l Lookup) (*StatusResponse, error) {
	w, err := s.find(ctx, l)
	if err != nil {
		return nil, err
	}
	return s.statusResponse(w), nil
}

// SubmitDeposit handles POST /v0/deposit/submit: the client reports the hash
// of the transaction it sent. Besides speeding detection up, this is the only
// way the service can learn about a deposit that did not carry the right
// reference, and so report its refund.
func (s *Service) SubmitDeposit(ctx context.Context, l Lookup, txHash string) (*StatusResponse, error) {
	hash := assets.NormalizeHash(txHash)
	if hash == "" || len(hash) > 128 || strings.ContainsAny(hash, " /?#") {
		return nil, badRequest("txHash is required")
	}
	w, err := s.find(ctx, l)
	if err != nil {
		return nil, err
	}
	if other, err := s.db.ByTxHash(ctx, hash); err == nil && other.ID != w.ID {
		return nil, badRequest("this transaction is already attached to another swap")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if !w.Terminal && w.DepositTxHash == "" && w.SubmittedTxHash != hash {
		if err := s.recordSubmission(ctx, w.ID, hash); err != nil {
			return nil, err
		}
	}
	// Check THORChain straight away so the answer reflects the submission.
	updated, err := s.reconcile(ctx, w.ID)
	if err != nil {
		s.log.Warn("reconciling after deposit submission failed", "id", w.ID, "error", err)
		if updated == nil {
			if updated, err = s.db.Get(ctx, w.ID); err != nil {
				return nil, err
			}
		}
	}
	return s.statusResponse(updated), nil
}

func (s *Service) recordSubmission(ctx context.Context, id, hash string) error {
	unlock := s.lockSwap(id)
	defer unlock()
	w, err := s.db.Get(ctx, id)
	if err != nil {
		return err
	}
	if w.Terminal || w.DepositTxHash != "" {
		return nil
	}
	w.SubmittedTxHash, w.LastError, w.UpdatedAt = hash, "", s.now()
	if w.Status == store.StatusPendingDeposit || w.Status == store.StatusFailed {
		w.Status = store.StatusKnownDepositTx
	}
	return s.db.UpdateProgress(ctx, w)
}
