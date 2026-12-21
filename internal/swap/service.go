package swap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/coldtill/thorswapapi/internal/assets"
	"github.com/coldtill/thorswapapi/internal/config"
	"github.com/coldtill/thorswapapi/internal/midgard"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/thornode"
	"github.com/coldtill/thorswapapi/internal/wallet"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

// Service is the swap engine behind the HTTP API.
type Service struct {
	cfg    *config.Config
	tn     *thornode.Client
	mg     *midgard.Client
	db     *store.Store
	wallet *wallet.Wallet // nil when no key is configured (dry quotes only)
	state  *chainState
	reg    *registrar
	log    *slog.Logger
	now    func() time.Time

	signKey ed25519.PrivateKey

	mu           sync.Mutex
	lastRefs     map[string]refHint // last reference seen per origin asset
	swapLocks    map[string]*sync.Mutex
	lastLateScan time.Time
}

type refHint struct {
	ref int64
	at  time.Time
}

// New wires a service. w may be nil.
func New(cfg *config.Config, tn *thornode.Client, mg *midgard.Client, db *store.Store, w *wallet.Wallet, log *slog.Logger) *Service {
	s := &Service{
		cfg: cfg, tn: tn, mg: mg, db: db, wallet: w, log: log,
		now:       time.Now,
		lastRefs:  map[string]refHint{},
		swapLocks: map[string]*sync.Mutex{},
	}
	s.state = &chainState{tn: tn, ttl: cfg.ChainStateCacheTTL, preferOneClickIDs: cfg.OneClickAssetIDs, now: func() time.Time { return s.now() }}
	seed := make([]byte, ed25519.SeedSize)
	if w != nil {
		s.reg = &registrar{w: w, tn: tn, chainID: cfg.ChainID, gasLimit: cfg.GasLimit}
		copy(seed, w.DeriveSecret("thorswapapi/quote-signing/v1"))
	} else if _, err := rand.Read(seed); err != nil {
		panic(err)
	}
	s.signKey = ed25519.NewKeyFromSeed(seed)
	return s
}

// SetClock replaces the time source (tests only).
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// WalletAddress returns the registration wallet's address, or "".
func (s *Service) WalletAddress() string {
	if s.wallet == nil {
		return ""
	}
	return s.wallet.Address()
}

// QuoteSigningKey returns the public key quote signatures verify against.
func (s *Service) QuoteSigningKey() string {
	return hex.EncodeToString(s.signKey.Public().(ed25519.PublicKey))
}

func (s *Service) sign(resp *QuoteResponse) {
	payload, _ := json.Marshal(struct {
		CorrelationID string          `json:"correlationId"`
		Timestamp     string          `json:"timestamp"`
		QuoteRequest  json.RawMessage `json:"quoteRequest"`
		Quote         Quote           `json:"quote"`
	}{resp.CorrelationID, resp.Timestamp, resp.QuoteRequest, resp.Quote})
	digest := sha256.Sum256(payload)
	resp.Signature = "ed25519:" + hex.EncodeToString(ed25519.Sign(s.signKey, digest[:]))
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// upstreamError turns a THORNode failure into a client-facing error.
func upstreamError(err error) error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return unavailable("timed out talking to THORChain")
	}
	return unavailable("THORChain is unavailable: %v", err)
}

// Tokens lists the supported assets in 1Click's token format.
func (s *Service) Tokens(ctx context.Context) ([]Token, error) {
	snap, err := s.state.get(ctx)
	if err != nil {
		return nil, upstreamError(err)
	}
	updated := snap.At.UTC().Format(timeLayout)
	out := make([]Token, 0, len(snap.Registry.List()))
	for _, a := range snap.Registry.List() {
		if !s.listed(a) {
			continue
		}
		out = append(out, Token{
			AssetID: a.ID, Decimals: a.Decimals, Blockchain: a.Blockchain, Symbol: a.Symbol,
			Price: a.PriceUSD, PriceUpdatedAt: updated, ContractAddress: a.ContractAddress, CoingeckoID: a.CoingeckoID,
		})
	}
	return out, nil
}

// listed reports whether an asset can be used on at least one side of a swap
// under the configured allow-lists.
func (s *Service) listed(a *assets.Asset) bool {
	return s.originAllowed(a) == nil || s.destinationAllowed(a) == nil
}

func inList(list []string, a *assets.Asset) bool {
	if len(list) == 0 {
		return true
	}
	for _, v := range list {
		if equalFold(v, a.Thor) || (a.OneClickID != "" && equalFold(v, a.OneClickID)) {
			return true
		}
	}
	return false
}

// originAllowed explains why an asset cannot be deposited, or returns nil.
func (s *Service) originAllowed(a *assets.Asset) *Error {
	switch {
	case a.IsNative():
		return badRequest("%s lives on THORChain itself and cannot be used as originAsset: there is no deposit address for it", a.Thor)
	case !a.IsGas && !s.cfg.AllowTokenOrigins:
		return badRequest("%s cannot be used as originAsset: THORChain only observes memo-less deposits of a chain's native coin, tokens must go through its router contract", a.Thor)
	case !inList(s.cfg.AllowedOrigins, a):
		return badRequest("%s is not enabled as originAsset on this instance", a.Thor)
	}
	return nil
}

func (s *Service) destinationAllowed(a *assets.Asset) *Error {
	if !inList(s.cfg.AllowedDestinations, a) {
		return badRequest("%s is not enabled as destinationAsset on this instance", a.Thor)
	}
	return nil
}

// Health describes the service's dependencies for the health endpoint.
type Health struct {
	OK              bool           `json:"ok"`
	Thornode        string         `json:"thornode"`
	Database        string         `json:"database"`
	MemolessHalted  bool           `json:"memolessHalted"`
	WalletAddress   string         `json:"walletAddress,omitempty"`
	WalletRune      string         `json:"walletRune,omitempty"`
	CanIssueQuotes  bool           `json:"canIssueQuotes"`
	QuoteSigningKey string         `json:"quoteSigningKey"`
	Swaps           map[string]int `json:"swaps,omitempty"`
}

// Health checks upstream reachability, the database and the wallet.
func (s *Service) Health(ctx context.Context) Health {
	h := Health{Thornode: "ok", Database: "ok", QuoteSigningKey: s.QuoteSigningKey(), WalletAddress: s.WalletAddress()}
	snap, err := s.state.get(ctx)
	if err != nil {
		h.Thornode = err.Error()
	} else {
		h.MemolessHalted = snap.MemolessHalted
	}
	if err := s.db.Ping(ctx); err != nil {
		h.Database = err.Error()
	} else if counts, err := s.db.Counts(ctx); err == nil {
		h.Swaps = counts
	}
	funded := false
	if s.wallet != nil && h.Thornode == "ok" {
		if bal, err := s.tn.RuneBalance(ctx, s.wallet.Address()); err == nil {
			h.WalletRune = assets.FormatUnits(parseBig(bal), 8)
			funded = parseBig(bal).Sign() > 0
		}
	}
	h.OK = h.Thornode == "ok" && h.Database == "ok"
	h.CanIssueQuotes = h.OK && funded && !h.MemolessHalted
	return h
}

func (s *Service) lockSwap(id string) func() {
	s.mu.Lock()
	l, ok := s.swapLocks[id]
	if !ok {
		l = &sync.Mutex{}
		s.swapLocks[id] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *Service) forgetSwapLock(id string) {
	s.mu.Lock()
	delete(s.swapLocks, id)
	s.mu.Unlock()
}

func equalFold(a, b string) bool { return strings.EqualFold(a, b) }
