package swap

import (
	"context"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/coldtill/thorswapapi/internal/assets"
	"github.com/coldtill/thorswapapi/internal/thornode"
)

// Snapshot is a consistent view of the network state quotes depend on.
type Snapshot struct {
	At       time.Time
	Registry *assets.Registry
	Inbound  map[string]thornode.InboundAddress

	Height         int64 // current THORChain block height
	MemolessHalted bool
	RefTTLBlocks   int64 // MemolessTxnTTL
	MaxRef         int64 // MemolessTxnRefCount
	BlockTime      time.Duration
}

// ReferenceExpired reports whether a reference registered at the given height
// can no longer be used. THORChain expires references by block height.
func (s *Snapshot) ReferenceExpired(registrationHeight int64) bool {
	return s.Height > registrationHeight+s.RefTTLBlocks
}

// ReferenceLifetime is how long a freshly registered reference stays usable.
func (s *Snapshot) ReferenceLifetime() time.Duration {
	return time.Duration(s.RefTTLBlocks) * s.BlockTime
}

// chainState caches the network state for a short time so that a burst of
// requests does not turn into a burst of upstream calls.
type chainState struct {
	tn                *thornode.Client
	ttl               time.Duration
	preferOneClickIDs bool
	now               func() time.Time

	mu   sync.Mutex
	snap *Snapshot
}

func (c *chainState) get(ctx context.Context) (*Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snap != nil && c.now().Sub(c.snap.At) < c.ttl {
		return c.snap, nil
	}
	snap, err := c.load(ctx)
	if err != nil {
		return nil, err
	}
	c.snap = snap
	return snap, nil
}

func (c *chainState) load(ctx context.Context) (*Snapshot, error) {
	pools, err := c.tn.Pools(ctx)
	if err != nil {
		return nil, err
	}
	inbound, err := c.tn.InboundAddresses(ctx)
	if err != nil {
		return nil, err
	}
	mimir, err := c.tn.Mimir(ctx)
	if err != nil {
		return nil, err
	}
	constants, err := c.tn.Constants(ctx)
	if err != nil {
		return nil, err
	}
	network, err := c.tn.Network(ctx)
	if err != nil {
		return nil, err
	}
	height, err := c.tn.Height(ctx)
	if err != nil {
		return nil, err
	}
	// Mimir overrides constants; its keys are the upper-cased constant names.
	value := func(name string, def int64) int64 {
		if v, ok := mimir[strings.ToUpper(name)]; ok && v >= 0 {
			return v
		}
		if v, ok := constants[name]; ok {
			return v
		}
		return def
	}
	snap := &Snapshot{
		At:             c.now(),
		Registry:       assets.Build(pools, network.RunePriceInTor, c.preferOneClickIDs),
		Inbound:        map[string]thornode.InboundAddress{},
		Height:         height,
		MemolessHalted: value("HaltMemoless", 0) > 0,
		RefTTLBlocks:   value("MemolessTxnTTL", 0),
		MaxRef:         value("MemolessTxnRefCount", 0),
		BlockTime:      time.Duration(value("BlockTimeMs", 6000)) * time.Millisecond,
	}
	for _, in := range inbound {
		snap.Inbound[in.Chain] = in
	}
	return snap, nil
}

func parseBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(strings.TrimSpace(s), 10)
	if !ok {
		return new(big.Int)
	}
	return v
}
