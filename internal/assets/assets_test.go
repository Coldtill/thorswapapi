package assets

import (
	"math/big"
	"testing"

	"github.com/coldtill/thorswapapi/internal/thornode"
)

func testRegistry(oneClick bool) *Registry {
	return Build([]thornode.Pool{
		{Asset: "BTC.BTC", Status: "Available", AssetTorPrice: "4498400000000"},
		{Asset: "ETH.ETH", Status: "Available", AssetTorPrice: "147797000000"},
		{Asset: "ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7", Status: "Available", Decimals: 6, AssetTorPrice: "100000000"},
		{Asset: "ETH.WBTC-0X2260FAC5E5542A773AA44FBCFEDF7C193BC2C599", Status: "Available", AssetTorPrice: "4498400000000"},
		{Asset: "BSC.USDT-0X55D398326F99059FF775485246999027B3197955", Status: "Available", AssetTorPrice: "100000000"},
		{Asset: "SOL.SOL", Status: "Available", Decimals: 9, AssetTorPrice: "5728000000"},
		{Asset: "GAIA.ATOM", Status: "Available", Decimals: 6, AssetTorPrice: "400000000"},
		{Asset: "ETH.FOX-0XC770EEFAD204B5180DF6A14EE197D99D808EE52D", Status: "Staged", AssetTorPrice: "1"},
		{Asset: "ETH.MYSTERY-0X0000000000000000000000000000000000000001", Status: "Available", AssetTorPrice: "1"},
		{Asset: "XMR.XMR", Status: "Available", AssetTorPrice: "1"},
	}, "80000000", oneClick)
}

func TestRegistry(t *testing.T) {
	r := testRegistry(true)
	check := func(thor string, decimals, refDecimals int, gas bool, id string) {
		t.Helper()
		a, ok := r.ByThor(thor)
		if !ok {
			t.Fatalf("%s missing", thor)
		}
		if a.Decimals != decimals || a.RefDecimals != refDecimals || a.IsGas != gas || a.ID != id {
			t.Errorf("%s = decimals %d ref %d gas %v id %s", thor, a.Decimals, a.RefDecimals, a.IsGas, a.ID)
		}
	}
	check("BTC.BTC", 8, 8, true, "nep141:btc.omft.near")
	check("ETH.ETH", 18, 8, true, "nep141:eth.omft.near")
	check("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7", 6, 6, false, "nep141:eth-0xdac17f958d2ee523a2206206994597c13d831ec7.omft.near")
	check("ETH.WBTC-0X2260FAC5E5542A773AA44FBCFEDF7C193BC2C599", 8, 8, false, "nep141:eth-0x2260fac5e5542a773aa44fbcfedf7c193bc2c599.omft.near")
	check("BSC.USDT-0X55D398326F99059FF775485246999027B3197955", 18, 8, false, "nep141:bnb-0x55d398326f99059ff775485246999027b3197955.omdep.near")
	check("SOL.SOL", 9, 8, true, "nep141:sol.omft.near")
	check("GAIA.ATOM", 6, 6, true, "GAIA.ATOM")
	check("THOR.RUNE", 8, 8, true, "THOR.RUNE")

	for _, absent := range []string{"ETH.FOX-0XC770EEFAD204B5180DF6A14EE197D99D808EE52D", "ETH.MYSTERY-0X0000000000000000000000000000000000000001", "XMR.XMR"} {
		if _, ok := r.ByThor(absent); ok {
			t.Errorf("%s should not be listed", absent)
		}
	}

	// Both notations resolve, case-insensitively, whatever the listing format.
	for _, reg := range []*Registry{r, testRegistry(false)} {
		for _, id := range []string{"btc.btc", "BTC.BTC", "nep141:btc.omft.near", "NEP141:BTC.OMFT.NEAR"} {
			if a, ok := reg.Lookup(id); !ok || a.Thor != "BTC.BTC" {
				t.Errorf("lookup(%s) failed", id)
			}
		}
	}
	if a, _ := testRegistry(false).ByThor("BTC.BTC"); a.ID != "BTC.BTC" {
		t.Errorf("thorchain id format: %s", a.ID)
	}
	if a, _ := r.ByThor("BTC.BTC"); a.PriceUSD != 44984 {
		t.Errorf("price = %v", a.PriceUSD)
	}
}

func TestConversions(t *testing.T) {
	r := testRegistry(true)
	eth, _ := r.ByThor("ETH.ETH")
	usdt, _ := r.ByThor("ETH.USDT-0XDAC17F958D2EE523A2206206994597C13D831EC7")
	wei, _ := new(big.Int).SetString("50200020000000000", 10)
	if got := eth.ToThor(wei).String(); got != "5020002" {
		t.Errorf("eth to thor = %s", got)
	}
	if got := eth.FromThor(big.NewInt(5020002)).String(); got != "50200020000000000" {
		t.Errorf("eth from thor = %s", got)
	}
	if got := usdt.ToThor(big.NewInt(1500020002)).String(); got != "150002000200" {
		t.Errorf("usdt to thor = %s", got)
	}
	if got := usdt.FromThor(big.NewInt(150002000299)).String(); got != "1500020002" {
		t.Errorf("usdt from thor = %s", got)
	}
	if got := eth.Format(wei); got != "0.05020002" {
		t.Errorf("format = %s", got)
	}
	if got := eth.USD(wei); got != "74.1941" {
		t.Errorf("usd = %s", got)
	}
	for in, want := range map[string]string{"0": "0", "100000000": "1", "150000000": "1.5", "1": "0.00000001"} {
		v, _ := new(big.Int).SetString(in, 10)
		if got := FormatUnits(v, 8); got != want {
			t.Errorf("FormatUnits(%s) = %s want %s", in, got, want)
		}
	}
}

func TestHashes(t *testing.T) {
	const h = "e6a181dc251e8867ce299c895270a28b40a0333fe5f26ab45652c0ae0edf7b7b"
	const up = "E6A181DC251E8867CE299C895270A28B40A0333FE5F26AB45652C0AE0EDF7B7B"
	for _, in := range []string{h, up, "0x" + h, " 0X" + up + " "} {
		if got := NormalizeHash(in); got != up {
			t.Errorf("NormalizeHash(%q) = %s", in, got)
		}
	}
	if got := NormalizeHash("5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnb"); got != "5VERv8NMvzbJMEkV8xnrLkEaWRtSz9CosKDYjCJjBRnb" {
		t.Errorf("non-hex hash changed: %s", got)
	}
	if f, u := ExplorerURL("ETH", up); f != "0x"+h || u != "https://etherscan.io/tx/0x"+h {
		t.Errorf("eth explorer = %s %s", f, u)
	}
	if f, u := ExplorerURL("BTC", up); f != h || u != "https://mempool.space/tx/"+h {
		t.Errorf("btc explorer = %s %s", f, u)
	}
	if f, u := ExplorerURL("THOR", up); f != up || u != "https://runescan.io/tx/"+up {
		t.Errorf("thor explorer = %s %s", f, u)
	}
}
