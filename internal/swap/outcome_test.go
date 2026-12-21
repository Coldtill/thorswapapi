package swap

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/coldtill/thorswapapi/internal/midgard"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/thornode"
)

// The fixtures in testdata are unmodified mainnet responses.

func loadStatus(t *testing.T, name string) *thornode.TxStatus {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var st thornode.TxStatus
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return &st
}

// A real memo-less swap: BTC paid to the vault with no memo, resolved by
// THORChain to reference 00100 and swapped to RUNE.
func TestOutcomeRealMemolessSwap(t *testing.T) {
	st := loadStatus(t, "status_success.json")
	w := &store.Swap{
		OriginAsset: "BTC.BTC", DestAsset: "THOR.RUNE",
		Memo: "=:r:thor1cjfvgdfephz4nk92w6yt8e6meeuvape6ysrj6q:25484946200/1/0:sto/sto:0/0",
	}
	o := deriveOutcome(w, st, true)
	if !o.done || !o.ownMemo || !o.hasSwapOut || o.hasRefund {
		t.Fatalf("outcome = %+v", o)
	}
	if o.deposited.String() != "200100" || o.swapped.String() != "25587726911" || o.refunded.Sign() != 0 {
		t.Fatalf("amounts: deposited %s swapped %s refunded %s", o.deposited, o.swapped, o.refunded)
	}

	// The same transaction seen from a swap registered with a different memo
	// is somebody else's execution.
	other := *w
	other.Memo = "=:LTC.LTC:ltc1qother:1/1/0"
	if o := deriveOutcome(&other, st, false); o.ownMemo || o.swapped.Sign() != 0 || !o.done {
		t.Fatalf("foreign outcome = %+v", o)
	}
}

// A real streaming swap that completed part-way: one outbound to the
// recipient and one refund of the unswapped remainder.
func TestOutcomeRealPartialRefund(t *testing.T) {
	st := loadStatus(t, "status_refund.json")
	w := &store.Swap{
		OriginAsset: "BTC.BTC", DestAsset: "ZEC.ZEC",
		Memo: "=:z:t1V3wFfRyDbtK6x1anhPXW1VvZnBpDMy4o8:4300007065/0/272:sto:0",
	}
	o := deriveOutcome(w, st, true)
	if !o.done || !o.hasSwapOut || !o.hasRefund {
		t.Fatalf("outcome = %+v", o)
	}
	if o.deposited.String() != "59931555" || o.swapped.String() != "3684410258" || o.refunded.String() != "8812401" {
		t.Fatalf("amounts: deposited %s swapped %s refunded %s", o.deposited, o.swapped, o.refunded)
	}
	if len(o.outTxs) != 1 || len(o.refundTxs) != 1 || o.refundTxs[0].ID != "3286F227C757F421F78DE984F3C314E3289072EDC8A12C6EF2A5C1857BCFDDEA" {
		t.Fatalf("txs: %+v / %+v", o.outTxs, o.refundTxs)
	}
}

func TestOutcomeInProgress(t *testing.T) {
	w := &store.Swap{OriginAsset: "BTC.BTC", DestAsset: "LTC.LTC", Memo: "m"}
	parse := func(s string) *thornode.TxStatus {
		var st thornode.TxStatus
		if err := json.Unmarshal([]byte(s), &st); err != nil {
			t.Fatal(err)
		}
		return &st
	}
	cases := map[string]string{
		"unknown hash":       `{"stages":{"inbound_observed":{"started":false,"completed":false}}}`,
		"awaiting finality":  `{"tx":{"id":"A","coins":[{"asset":"BTC.BTC","amount":"1"}],"memo":"m"},"stages":{"inbound_observed":{"completed":true},"inbound_finalised":{"completed":false}}}`,
		"swap pending":       `{"tx":{"id":"A","coins":[{"asset":"BTC.BTC","amount":"1"}],"memo":"m"},"stages":{"inbound_finalised":{"completed":true},"swap_status":{"pending":true},"swap_finalised":{"completed":false}}}`,
		"outbound scheduled": `{"tx":{"id":"A","coins":[{"asset":"BTC.BTC","amount":"1"}],"memo":"m"},"planned_out_txs":[{"chain":"LTC","coin":{"asset":"LTC.LTC","amount":"5"}}],"stages":{"inbound_finalised":{"completed":true},"swap_status":{"pending":false},"swap_finalised":{"completed":true},"outbound_signed":{"completed":false}}}`,
		"one of two sent":    `{"tx":{"id":"A","coins":[{"asset":"BTC.BTC","amount":"1"}],"memo":"m"},"planned_out_txs":[{"chain":"LTC","coin":{"asset":"LTC.LTC","amount":"5"}},{"chain":"BTC","coin":{"asset":"BTC.BTC","amount":"1"},"refund":true}],"out_txs":[{"id":"B","chain":"LTC","coins":[{"asset":"LTC.LTC","amount":"5"}],"memo":"OUT:A"}],"stages":{"inbound_finalised":{"completed":true},"swap_status":{"pending":false},"swap_finalised":{"completed":true},"outbound_signed":{"completed":false}}}`,
	}
	for name, body := range cases {
		if o := deriveOutcome(w, parse(body), true); o.done {
			t.Errorf("%s: reported done", name)
		}
	}
	// Settled with nothing scheduled: only Midgard can say it is finished.
	o := deriveOutcome(w, parse(`{"tx":{"id":"A","coins":[{"asset":"BTC.BTC","amount":"1"}],"memo":"m"},"stages":{"inbound_finalised":{"completed":true},"swap_status":{"pending":false},"swap_finalised":{"completed":true}}}`), true)
	if o.done || !o.noOutbounds {
		t.Errorf("no-outbound case: %+v", o)
	}
}

func TestMidgardFixtures(t *testing.T) {
	for name, wantReason := range map[string]string{"actions_success.json": "", "actions_refund.json": "swap has been completed"} {
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Actions []midgard.Action `json:"actions"`
		}
		if err := json.Unmarshal(data, &out); err != nil || len(out.Actions) != 1 {
			t.Fatalf("%s: %v (%d actions)", name, err, len(out.Actions))
		}
		a := out.Actions[0]
		if a.Status != "success" || a.RefundReason() != wantReason || a.Time().Year() < 2025 || a.In[0].TxID == "" {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

func TestNormalizeReference(t *testing.T) {
	for in, want := range map[string]string{"r:00042": "00042", "R:42": "00042", "42": "00042", " 00042 ": "00042", "123456": "123456", "": "", "r:": "", "abc": "", "-1": ""} {
		if got := normalizeReference(in, 5); got != want {
			t.Errorf("normalizeReference(%q) = %q, want %q", in, got, want)
		}
	}
}
