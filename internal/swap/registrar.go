package swap

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/coldtill/thorswapapi/internal/thornode"
	"github.com/coldtill/thorswapapi/internal/wallet"
)

var expectedSequence = regexp.MustCompile(`expected (\d+)`)

// registrar signs and broadcasts reference memo registrations. Transactions
// from one account must use consecutive sequence numbers, so signing and
// broadcasting is serialised; waiting for inclusion is not.
type registrar struct {
	w        *wallet.Wallet
	tn       *thornode.Client
	chainID  string
	gasLimit uint64

	mu      sync.Mutex
	account *thornode.Account // nil until fetched, and after any failure
}

// broadcast signs and submits the registration and returns its hash.
func (r *registrar) broadcast(ctx context.Context, memo string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for attempt := 0; ; attempt++ {
		if r.account == nil {
			acct, err := r.tn.Account(ctx, r.w.Address())
			if err != nil {
				return "", err
			}
			r.account = acct
		}
		raw, err := r.w.BuildDepositTx(wallet.TxParams{
			ChainID: r.chainID, AccountNumber: r.account.AccountNumber, Sequence: r.account.Sequence,
			GasLimit: r.gasLimit, Memo: memo, CoinAmount: "0",
		})
		if err != nil {
			return "", err
		}
		hash, err := r.tn.Broadcast(ctx, raw)
		if err != nil {
			var be *thornode.BroadcastError
			if errors.As(err, &be) && be.SequenceMismatch() && attempt < 2 {
				// The node says which sequence it wants, counting transactions
				// of ours still in its mempool, which a fresh account query
				// would not.
				if m := expectedSequence.FindStringSubmatch(be.RawLog); m != nil {
					if seq, perr := strconv.ParseUint(m[1], 10, 64); perr == nil {
						r.account.Sequence = seq
						continue
					}
				}
				r.account = nil
				continue
			}
			// Whatever went wrong, the cached sequence can no longer be trusted.
			r.account = nil
			return "", err
		}
		r.account.Sequence++
		return hash, nil
	}
}

func (r *registrar) reset() {
	r.mu.Lock()
	r.account = nil
	r.mu.Unlock()
}

// register broadcasts a REFERENCE memo and waits until THORChain has assigned
// it a reference number.
func (r *registrar) register(ctx context.Context, asset, memo string, wait time.Duration) (*thornode.ReferenceMemo, error) {
	hash, err := r.broadcast(ctx, "REFERENCE:"+asset+":"+memo)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	delay := 500 * time.Millisecond
	for {
		rm, err := r.tn.MemoByHash(ctx, hash)
		if err == nil && rm.Reference != "" {
			if rm.Memo != memo || rm.Asset != asset {
				return nil, fmt.Errorf("registration %s returned a different memo than was submitted", hash)
			}
			return rm, nil
		}
		if err != nil && !thornode.IsNotFound(err) && !thornode.IsUpstream(err) {
			return nil, err
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if delay < 2*time.Second {
			delay += 500 * time.Millisecond
		}
	}
	// The transaction was accepted into the mempool but no reference appeared.
	// It either failed during execution (typically: not enough RUNE) or was
	// never included; either way the next attempt must re-read the sequence.
	r.reset()
	if res, err := r.tn.NativeTx(ctx, hash); err == nil && res.Found && res.Code != 0 {
		return nil, fmt.Errorf("registration transaction %s failed: %s", hash, res.RawLog)
	}
	return nil, fmt.Errorf("registration transaction %s was not confirmed within %s", hash, wait)
}
