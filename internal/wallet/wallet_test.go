package wallet

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// A real mainnet MsgDeposit transaction (block 29195917, account 157283).
// Re-encoding it field by field must reproduce the exact bytes, and its
// signature must verify against our SignDoc encoding. Together these prove the
// hand-rolled encoder matches what THORChain accepts.
func loadRealTx(t *testing.T) []byte {
	t.Helper()
	b64, err := os.ReadFile("testdata/msgdeposit.b64")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b64)))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRealTransactionRoundTrip(t *testing.T) {
	raw := loadRealTx(t)
	d, err := DecodeDepositTx(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.TypeURL != msgDepositTypeURL {
		t.Fatalf("type url = %q", d.TypeURL)
	}
	if !strings.HasPrefix(d.Memo, "=<:TRON~TRX:") {
		t.Fatalf("memo = %q", d.Memo)
	}
	addr, _ := Bech32Encode("thor", d.Signer)
	if addr != "thor1ahnp2uc6g253gmwqfyca802kswfxgsrwzhe9az" {
		t.Fatalf("signer = %s", addr)
	}
	if got, _ := Bech32Encode("thor", AddressBytes(d.PubKey)); got != addr {
		t.Fatalf("address derived from pubkey = %s", got)
	}

	// Re-encode every part with our encoder and compare bytes.
	bodyFields, _ := parseFields(d.Body)
	txMemo, _ := firstField(bodyFields, 2)
	body := encodeBody(encodeMsgDeposit(d.CoinAmount, d.Memo, d.Signer), string(txMemo.data))
	if !bytes.Equal(body, d.Body) {
		t.Fatalf("body mismatch:\n got %x\nwant %x", body, d.Body)
	}
	auth := encodeAuthInfo(d.PubKey, TxParams{Sequence: d.Sequence, GasLimit: d.GasLimit, FeeDenom: "rune", FeeAmount: "2000000"})
	if !bytes.Equal(auth, d.AuthInfo) {
		t.Fatalf("auth info mismatch:\n got %x\nwant %x", auth, d.AuthInfo)
	}
	if got := encodeTxRaw(body, auth, d.Signature); !bytes.Equal(got, raw) {
		t.Fatal("tx raw mismatch")
	}

	if !d.VerifySignature("thorchain-1", 157283) {
		t.Fatal("real mainnet signature does not verify against our SignDoc encoding")
	}
	if d.VerifySignature("thorchain-1", 157284) {
		t.Fatal("signature verified with the wrong account number")
	}
}

func TestBuildDepositTx(t *testing.T) {
	w, err := FromPrivateKeyHex(strings.Repeat("11", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	memo := "REFERENCE:BTC.BTC:=:LTC.LTC:ltc1qqafgm72eauu4lvem68pxpza87qeyvcvlha0me7:100/1/0"
	raw, err := w.BuildDepositTx(TxParams{ChainID: "thorchain-1", AccountNumber: 42, Sequence: 7, GasLimit: 600000000, Memo: memo})
	if err != nil {
		t.Fatal(err)
	}
	d, err := DecodeDepositTx(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.Memo != memo || d.CoinAmount != "0" || d.Sequence != 7 || d.GasLimit != 600000000 {
		t.Fatalf("decoded = %+v", d)
	}
	if !bytes.Equal(d.Signer, w.addrBytes) || !bytes.Equal(d.PubKey, w.pubKey) {
		t.Fatal("signer/pubkey mismatch")
	}
	if !d.VerifySignature("thorchain-1", 42) {
		t.Fatal("signature does not verify")
	}
	if d.VerifySignature("thorchain-2", 42) {
		t.Fatal("signature verified for the wrong chain id")
	}
	// Deterministic (RFC 6979) signing means identical inputs give identical bytes.
	again, _ := w.BuildDepositTx(TxParams{ChainID: "thorchain-1", AccountNumber: 42, Sequence: 7, GasLimit: 600000000, Memo: memo})
	if !bytes.Equal(raw, again) {
		t.Fatal("signing is not deterministic")
	}
	if len(TxHash(raw)) != 64 || TxHash(raw) != strings.ToUpper(TxHash(raw)) {
		t.Fatal("tx hash format")
	}
}

// BIP-32 test vector 1.
func TestBIP32Vector(t *testing.T) {
	seed, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	cases := []struct {
		path []uint32
		want string
	}{
		{[]uint32{0 | hardened}, "edb2e14f9ee77d26dd93b4ecede8d16ed408ce149b6cd80b0715a2d911a0afea"},
		{[]uint32{0 | hardened, 1}, "3c6cb8d0f6a264c91ea8b5030fadaa8e538b020f0a387421a12de9319dc93368"},
		{[]uint32{0 | hardened, 1, 2 | hardened}, "cbce0d719ecf7431d88e6a89fa1483e02e35092af60c042b1df2ff59fa424dca"},
	}
	for _, c := range cases {
		key, err := derivePath(seed, c.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(key); got != c.want {
			t.Errorf("path %v: got %s want %s", c.path, got, c.want)
		}
	}
}

func TestMnemonic(t *testing.T) {
	phrase := "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	a, err := FromMnemonic(phrase, "", "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := FromMnemonic("  "+strings.ToUpper(phrase)+"\n", "", "")
	if a.Address() != b.Address() {
		t.Fatal("mnemonic normalisation changed the address")
	}
	if !strings.HasPrefix(a.Address(), "thor1") || len(a.Address()) != 43 {
		t.Fatalf("address = %s", a.Address())
	}
	if _, err := FromMnemonic("too short", "", ""); err == nil {
		t.Fatal("expected error for a short mnemonic")
	}
}

func TestBech32RoundTrip(t *testing.T) {
	hrp, data, err := Bech32Decode("thor1ahnp2uc6g253gmwqfyca802kswfxgsrwzhe9az")
	if err != nil || hrp != "thor" || hex.EncodeToString(data) != "ede615731a42a9146dc04931d3bd56839264406e" {
		t.Fatalf("decode: %s %x %v", hrp, data, err)
	}
	if _, _, err := Bech32Decode("thor1ahnp2uc6g253gmwqfyca802kswfxgsrwzhe9aq"); err == nil {
		t.Fatal("expected checksum error")
	}
}
