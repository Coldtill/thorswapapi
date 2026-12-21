// Package assets maps between THORChain asset notation (BTC.BTC), 1Click
// asset ids (nep141:btc.omft.near) and native on-chain precision.
package assets

import (
	_ "embed"
	"encoding/json"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/coldtill/thorswapapi/internal/thornode"
)

//go:embed aliases.json
var aliasesJSON []byte

type alias struct {
	Asset           string `json:"asset"`
	AssetID         string `json:"assetId"`
	Decimals        int    `json:"decimals"`
	ContractAddress string `json:"contractAddress"`
	CoingeckoID     string `json:"coingeckoId"`
}

var aliases = func() map[string]alias {
	var list []alias
	if err := json.Unmarshal(aliasesJSON, &list); err != nil {
		panic("assets: invalid embedded aliases.json: " + err.Error())
	}
	m := make(map[string]alias, len(list))
	for _, a := range list {
		m[a.Asset] = a
	}
	return m
}()

type chainInfo struct {
	blockchain  string // 1Click blockchain name
	gasSymbol   string
	gasDecimals int // native precision of the gas asset
	refDecimals int // THORNode's GetGasAssetDecimal, clamped to 8
	explorer    string
	hashStyle   int
}

const (
	hashLower = iota
	hashLower0x
	hashUpper
)

var chains = map[string]chainInfo{
	"BTC":  {"btc", "BTC", 8, 8, "https://mempool.space/tx/", hashLower},
	"ETH":  {"eth", "ETH", 18, 8, "https://etherscan.io/tx/", hashLower0x},
	"BSC":  {"bsc", "BNB", 18, 8, "https://bscscan.com/tx/", hashLower0x},
	"AVAX": {"avax", "AVAX", 18, 8, "https://snowtrace.io/tx/", hashLower0x},
	"BASE": {"base", "ETH", 18, 8, "https://basescan.org/tx/", hashLower0x},
	"BCH":  {"bch", "BCH", 8, 8, "https://blockchair.com/bitcoin-cash/transaction/", hashLower},
	"LTC":  {"ltc", "LTC", 8, 8, "https://blockchair.com/litecoin/transaction/", hashLower},
	"DOGE": {"doge", "DOGE", 8, 8, "https://blockchair.com/dogecoin/transaction/", hashLower},
	"ZEC":  {"zec", "ZEC", 8, 8, "https://blockchair.com/zcash/transaction/", hashLower},
	"GAIA": {"gaia", "ATOM", 6, 6, "https://www.mintscan.io/cosmos/tx/", hashUpper},
	"SOL":  {"sol", "SOL", 9, 8, "https://solscan.io/tx/", hashUpper},
	"TRON": {"tron", "TRX", 6, 6, "https://tronscan.org/#/transaction/", hashLower},
	"XRP":  {"xrp", "XRP", 6, 6, "https://xrpscan.com/tx/", hashUpper},
	"THOR": {"thor", "RUNE", 8, 8, "https://runescan.io/tx/", hashUpper},
}

// Native precision of well-known tokens whose pools do not report decimals and
// that have no 1Click alias. Tokens missing from every source are not listed
// by the API: guessing a precision would mis-scale amounts.
var tokenDecimals = map[string]int{
	"BSC.BTCB-0X7130D2A12B9BCBFAE4F2634D864A1EE1CE3EAD9C": 18,
	"BSC.BUSD-0XE9E7CEA3DEDCA5984780BAFC599BD69ADD087D56": 18,
	"BSC.ETH-0X2170ED0880AC9A755FD29B2688956BD959F933F8":  18,
	"ETH.LUSD-0X5F98805A4E8BE255A32880FDEC7F6728C6568BA0": 18,
	"ETH.USDP-0X8E870D67F660D95D5BE530380D0EC0BD388289E1": 18,
	"ETH.THOR-0XA5F2211B9B8170F694421F2046281775E8468044": 18,
	"ETH.TGT-0X108A850856DB3F85D0269A2693D896B394C80325":  18,
}

// RuneAsset is the THORChain notation of native RUNE.
const RuneAsset = "THOR.RUNE"

// Asset is one swappable asset.
type Asset struct {
	Thor            string // THORChain notation, e.g. BTC.BTC
	Chain           string // THORChain chain, e.g. BTC
	Symbol          string
	ID              string // id exposed by the API
	OneClickID      string // 1Click alias, if one exists
	Blockchain      string // 1Click-style blockchain name
	ContractAddress string
	CoingeckoID     string
	Decimals        int // native on-chain precision
	RefDecimals     int // precision THORNode extracts memoless references at
	IsGas           bool
	PriceUSD        float64
}

// IsNative reports whether the asset lives on THORChain itself.
func (a *Asset) IsNative() bool { return a.Chain == "THOR" }

// ToThor converts a native base-unit amount to THORChain 1e8 units (truncating).
func (a *Asset) ToThor(native *big.Int) *big.Int { return rescale(native, a.Decimals, 8) }

// FromThor converts a THORChain 1e8-unit amount to native base units.
func (a *Asset) FromThor(thor *big.Int) *big.Int { return rescale(thor, 8, a.Decimals) }

// Format renders a native base-unit amount as a decimal string.
func (a *Asset) Format(native *big.Int) string { return FormatUnits(native, a.Decimals) }

// USD values a native base-unit amount at the asset's current price.
func (a *Asset) USD(native *big.Int) string {
	f, _ := new(big.Float).SetInt(native).Float64()
	for i := 0; i < a.Decimals; i++ {
		f /= 10
	}
	return strconv.FormatFloat(f*a.PriceUSD, 'f', 4, 64)
}

func rescale(v *big.Int, from, to int) *big.Int {
	out := new(big.Int).Set(v)
	if to > from {
		return out.Mul(out, pow10(to-from))
	}
	return out.Quo(out, pow10(from-to))
}

func pow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

// FormatUnits renders an integer amount with the given number of decimals,
// trimming trailing zeros ("1.5", "0.00020002", "42").
func FormatUnits(v *big.Int, decimals int) string {
	neg := v.Sign() < 0
	s := new(big.Int).Abs(v).String()
	if decimals > 0 {
		for len(s) <= decimals {
			s = "0" + s
		}
		s = strings.TrimRight(s[:len(s)-decimals]+"."+s[len(s)-decimals:], "0")
		s = strings.TrimSuffix(s, ".")
	}
	if neg {
		s = "-" + s
	}
	return s
}

// Registry is an immutable snapshot of the supported assets.
type Registry struct {
	list   []*Asset
	byThor map[string]*Asset
	byID   map[string]*Asset
}

// Build creates a registry from the current pools. runePriceTor is the RUNE
// price in 1e8 USD units. When preferOneClickIDs is set, assets with a known
// 1Click id are listed under it; either notation is always accepted as input.
func Build(pools []thornode.Pool, runePriceTor string, preferOneClickIDs bool) *Registry {
	r := &Registry{byThor: map[string]*Asset{}, byID: map[string]*Asset{}}
	add := func(a *Asset) {
		if al, ok := aliases[a.Thor]; ok {
			a.OneClickID = al.AssetID
			a.CoingeckoID = al.CoingeckoID
			if al.ContractAddress != "" {
				a.ContractAddress = al.ContractAddress
			}
		}
		a.ID = a.Thor
		if preferOneClickIDs && a.OneClickID != "" {
			a.ID = a.OneClickID
		}
		r.list = append(r.list, a)
		r.byThor[a.Thor] = a
		r.byID[strings.ToLower(a.Thor)] = a
		if a.OneClickID != "" {
			r.byID[strings.ToLower(a.OneClickID)] = a
		}
	}
	add(&Asset{Thor: RuneAsset, Chain: "THOR", Symbol: "RUNE", Blockchain: "thor", Decimals: 8, RefDecimals: 8, IsGas: true, PriceUSD: torPrice(runePriceTor)})
	for _, p := range pools {
		if p.Status != "Available" {
			continue
		}
		chain, rest, ok := strings.Cut(p.Asset, ".")
		info, known := chains[chain]
		if !ok || !known {
			continue
		}
		symbol, contract, _ := strings.Cut(rest, "-")
		a := &Asset{Thor: p.Asset, Chain: chain, Symbol: symbol, Blockchain: info.blockchain, PriceUSD: torPrice(p.AssetTorPrice)}
		switch {
		case contract == "" && symbol == info.gasSymbol:
			a.IsGas, a.Decimals, a.RefDecimals = true, info.gasDecimals, info.refDecimals
		case chain == "THOR":
			a.Decimals, a.RefDecimals = 8, 8
		default:
			a.RefDecimals = p.Decimals
			if a.RefDecimals == 0 || a.RefDecimals > 8 {
				a.RefDecimals = 8
			}
			switch al, hasAlias := aliases[p.Asset]; {
			case p.Decimals > 0 && p.Decimals < 8:
				// Pools only report a precision when it is below THORChain's 8.
				a.Decimals = p.Decimals
			case hasAlias:
				a.Decimals = al.Decimals
			default:
				a.Decimals = tokenDecimals[p.Asset]
			}
			if a.Decimals < a.RefDecimals {
				continue // unknown or inconsistent precision
			}
			a.ContractAddress = contract
			if info.hashStyle == hashLower0x {
				a.ContractAddress = strings.ToLower(contract)
			}
		}
		add(a)
	}
	sort.SliceStable(r.list, func(i, j int) bool { return r.list[i].Thor < r.list[j].Thor })
	return r
}

func torPrice(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v / 1e8
}

// List returns all assets ordered by THORChain notation.
func (r *Registry) List() []*Asset { return r.list }

// Lookup resolves an asset by API id, 1Click id or THORChain notation.
func (r *Registry) Lookup(id string) (*Asset, bool) {
	a, ok := r.byID[strings.ToLower(strings.TrimSpace(id))]
	return a, ok
}

// ByThor resolves an asset by exact THORChain notation.
func (r *Registry) ByThor(asset string) (*Asset, bool) {
	a, ok := r.byThor[asset]
	return a, ok
}

// ExplorerURL returns a block-explorer link for a transaction on a chain and
// the hash formatted the way that chain's tooling expects.
func ExplorerURL(chain, hash string) (formatted, link string) {
	info, ok := chains[chain]
	if !ok {
		return hash, ""
	}
	h := strings.TrimPrefix(strings.TrimPrefix(hash, "0x"), "0X")
	switch info.hashStyle {
	case hashLower:
		h = strings.ToLower(h)
	case hashLower0x:
		h = "0x" + strings.ToLower(h)
	}
	return h, info.explorer + h
}

// NormalizeHash converts a transaction hash as a wallet or explorer shows it
// into THORChain's form: upper-case hex without a 0x prefix. Hashes that are
// not hex (Solana signatures) are returned unchanged.
func NormalizeHash(hash string) string {
	h := strings.TrimSpace(hash)
	trimmed := strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	if len(trimmed) != 64 {
		return h
	}
	for _, c := range trimmed {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return h
		}
	}
	return strings.ToUpper(trimmed)
}
