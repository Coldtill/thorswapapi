package memoless

import (
	"math/big"
	"testing"
)

func bi(s string) *big.Int { v, _ := new(big.Int).SetString(s, 10); return v }

func TestEncodeWorkedExamples(t *testing.T) {
	// The examples below were checked against THORNode's
	// /thorchain/memo/check endpoint and its ExtractReferenceFromAmount source.
	cases := []struct {
		name           string
		native, refDec int
		requested      string
		ref            int64
		mode           Rounding
		want           string
	}{
		{"BTC 0.05", 8, 8, "5000000", 20002, Nearest, "5020002"},
		{"ETH 0.05 (18 decimals -> 1e10 wei units)", 18, 8, "50000000000000000", 20002, Nearest, "50200020000000000"},
		{"USDT 1500 (6 decimals -> native units)", 6, 6, "1500000000", 20002, Nearest, "1500020002"},
		{"ATOM 50 (regression suite: 50000100 -> 00001)", 6, 6, "50000100", 1, Nearest, "50000001"},
		{"SOL uses 1e8 units despite 9 decimals", 9, 8, "1000000000", 77, Nearest, "1000000770"},
		{"nearest rounds down a block", 8, 8, "5010000", 99000, Nearest, "4999000"},
		{"nearest rounds up a block", 8, 8, "5090000", 1000, Nearest, "5101000"},
		{"up never goes below the request", 8, 8, "5010000", 5, Up, "5100005"},
		{"up keeps an exact match", 8, 8, "5000005", 5, Up, "5000005"},
		{"up with sub-unit dust needs the next block", 18, 8, "50000050000000001", 5, Up, "51000050000000000"},
		{"tiny amounts fall back to the bare reference", 8, 8, "20000", 20002, Nearest, "20002"},
		{"tiny amounts never go negative", 8, 8, "100", 90000, Nearest, "90000"},
	}
	for _, c := range cases {
		s, err := NewScheme(c.native, c.refDec, 99999)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, err := s.Encode(bi(c.requested), c.ref, c.mode)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.String() != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
		if ref, clean := s.Extract(got); ref != c.ref || !clean {
			t.Errorf("%s: extract(%s) = %d clean=%v", c.name, got, ref, clean)
		}
	}
}

func TestEncodeProperties(t *testing.T) {
	s, _ := NewScheme(8, 8, 99999)
	half := big.NewInt(s.Modulus / 2)
	for _, req := range []string{"1", "49999", "50000", "100000", "123456789", "999999999999"} {
		for _, ref := range []int64{1, 2, 49999, 50000, 50001, 99999} {
			requested := bi(req)
			near, _ := s.Encode(requested, ref, Nearest)
			up, _ := s.Encode(requested, ref, Up)
			if up.Cmp(requested) < 0 {
				t.Fatalf("up(%s,%d) = %s is below the request", req, ref, up)
			}
			if new(big.Int).Sub(up, requested).Cmp(big.NewInt(s.Modulus)) >= 0 {
				t.Fatalf("up(%s,%d) = %s overshoots by a full block", req, ref, up)
			}
			if near.Sign() <= 0 {
				t.Fatalf("nearest(%s,%d) = %s", req, ref, near)
			}
			// Nearest is within half a block unless that would be non-positive.
			if d := new(big.Int).Abs(new(big.Int).Sub(near, requested)); d.Cmp(half) > 0 && requested.Cmp(half) > 0 {
				t.Fatalf("nearest(%s,%d) = %s is more than half a block away", req, ref, near)
			}
			for _, v := range []*big.Int{near, up} {
				if got, clean := s.Extract(v); got != ref || !clean {
					t.Fatalf("extract(%s) = %d", v, got)
				}
			}
		}
	}
}

func TestSchemeHelpers(t *testing.T) {
	s, _ := NewScheme(18, 8, 99999)
	if s.Digits != 5 || s.Modulus != 100000 || s.Unit.String() != "10000000000" {
		t.Fatalf("scheme = %+v", s)
	}
	if s.Granularity().String() != "1000000000000000" { // 0.001 ETH
		t.Fatalf("granularity = %s", s.Granularity())
	}
	if s.Format(42) != "00042" {
		t.Fatalf("format = %s", s.Format(42))
	}
	if s.Next(99999) != 1 || s.Next(7) != 8 {
		t.Fatal("next")
	}
	if _, clean := s.Extract(bi("50200020000000001")); clean {
		t.Fatal("amount with sub-unit dust reported clean")
	}
	if _, err := s.Encode(bi("1000"), 0, Nearest); err == nil {
		t.Fatal("zero reference must be rejected")
	}
	if _, err := s.Encode(bi("1000"), 100000, Nearest); err == nil {
		t.Fatal("out-of-range reference must be rejected")
	}
	if c, err := NewScheme(9, 9, 99999); err != nil || c.Unit.String() != "10" {
		t.Fatalf("refDecimals above 8 are clamped: %+v %v", c, err)
	}
	if _, err := NewScheme(6, 8, 99999); err == nil {
		t.Fatal("native precision below the reference precision must be rejected")
	}
}
