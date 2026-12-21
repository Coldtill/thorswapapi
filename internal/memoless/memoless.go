// Package memoless implements the amount arithmetic behind THORChain
// reference memos ("memoless swaps").
//
// A reference memo is registered on THORChain and assigned a short numeric
// reference. A plain transfer to the vault, with no memo, is then matched to
// that registration by the trailing digits of its amount. THORNode extracts the
// reference like this (x/thorchain/handler_observed_tx_helpers.go):
//
//	amount is the observed amount in THORChain 1e8 units
//	if assetDecimals < 8 { amount /= 10^(8-assetDecimals) }
//	reference = amount % 10^digits        (zero is invalid)
//
// So the reference lives in the last digits of the amount expressed in a
// "reference unit": 1e-8 of a coin for assets with 8 or more decimals, and the
// asset's own base unit for assets with fewer.
package memoless

import (
	"fmt"
	"math/big"
)

// Rounding selects which payable amount to pick for a requested amount.
type Rounding int

const (
	// Nearest picks the payable amount closest to the requested one.
	Nearest Rounding = iota
	// Up picks the smallest payable amount that is >= the requested one.
	Up
)

// Scheme describes how references are embedded for one asset.
type Scheme struct {
	// Unit is the size of one reference unit in the asset's native base units
	// (1e10 wei for ETH, 1 satoshi for BTC, 1 base unit for 6-decimal assets).
	Unit *big.Int
	// Modulus is 10^digits, e.g. 100000 for five-digit references.
	Modulus int64
	// Digits is the reference width used for zero padding.
	Digits int
}

// NewScheme builds the scheme for an asset. nativeDecimals is the asset's
// real on-chain precision; refDecimals is the precision THORNode uses when
// extracting the reference (see RefDecimals in package assets); maxRef is the
// MemolessTxnRefCount constant (99999 on mainnet).
func NewScheme(nativeDecimals, refDecimals int, maxRef int64) (Scheme, error) {
	if maxRef < 9 {
		return Scheme{}, fmt.Errorf("invalid reference count %d", maxRef)
	}
	if refDecimals > 8 {
		refDecimals = 8
	}
	if refDecimals < 0 || nativeDecimals < refDecimals {
		return Scheme{}, fmt.Errorf("invalid decimals native=%d ref=%d", nativeDecimals, refDecimals)
	}
	digits := len(fmt.Sprintf("%d", maxRef))
	mod := int64(1)
	for i := 0; i < digits; i++ {
		mod *= 10
	}
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(nativeDecimals-refDecimals)), nil)
	return Scheme{Unit: unit, Modulus: mod, Digits: digits}, nil
}

// Granularity is the spacing, in native base units, between two payable
// amounts carrying the same reference.
func (s Scheme) Granularity() *big.Int {
	return new(big.Int).Mul(s.Unit, big.NewInt(s.Modulus))
}

// Encode returns the amount, in native base units, that carries ref and best
// matches the requested amount under the given rounding.
func (s Scheme) Encode(requested *big.Int, ref int64, mode Rounding) (*big.Int, error) {
	if ref <= 0 || ref >= s.Modulus {
		return nil, fmt.Errorf("reference %d out of range", ref)
	}
	if requested.Sign() <= 0 {
		return nil, fmt.Errorf("amount must be positive")
	}
	mod := big.NewInt(s.Modulus)
	r := big.NewInt(ref)
	units := new(big.Int).Quo(requested, s.Unit)
	exact := new(big.Int).Mul(units, s.Unit).Cmp(requested) == 0
	block := new(big.Int).Quo(units, mod)
	block.Mul(block, mod)

	candidate := func(b *big.Int) *big.Int { return new(big.Int).Add(b, r) }
	lower, mid, upper := candidate(new(big.Int).Sub(block, mod)), candidate(block), candidate(new(big.Int).Add(block, mod))

	var chosen *big.Int
	switch mode {
	case Up:
		// mid covers the request if it is >= the requested amount in units; a
		// request with sub-unit dust needs strictly more than its truncation.
		if mid.Cmp(units) > 0 || (exact && mid.Cmp(units) == 0) {
			chosen = mid
		} else {
			chosen = upper
		}
	default:
		chosen = mid
		best := new(big.Int).Abs(new(big.Int).Sub(mid, units))
		for _, c := range []*big.Int{lower, upper} {
			if c.Sign() <= 0 {
				continue
			}
			if d := new(big.Int).Abs(new(big.Int).Sub(c, units)); d.Cmp(best) < 0 {
				chosen, best = c, d
			}
		}
	}
	return chosen.Mul(chosen, s.Unit), nil
}

// Extract returns the reference THORNode would read from a native amount, and
// whether the amount is "clean" (no precision below the reference unit, which
// THORChain would silently truncate). A zero reference is invalid on-chain.
func (s Scheme) Extract(amount *big.Int) (ref int64, clean bool) {
	units, rem := new(big.Int).QuoRem(amount, s.Unit, new(big.Int))
	return new(big.Int).Mod(units, big.NewInt(s.Modulus)).Int64(), rem.Sign() == 0
}

// Format zero-pads a reference the way THORNode reports it ("00042").
func (s Scheme) Format(ref int64) string { return fmt.Sprintf("%0*d", s.Digits, ref) }

// Next returns the reference THORNode would assign after ref, assuming no
// other registrations happen in between. References run 1..Modulus-1.
func (s Scheme) Next(ref int64) int64 {
	if ref+1 >= s.Modulus {
		return 1
	}
	return ref + 1
}
