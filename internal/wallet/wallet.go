// Package wallet holds the THORChain hot wallet used to register reference
// memos. It derives keys, builds and signs the one transaction type the
// service needs (MsgDeposit), and nothing else.
package wallet

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/ripemd160" //nolint:staticcheck // required by the Cosmos address scheme
)

const (
	// DefaultHRP is the bech32 prefix of THORChain mainnet addresses.
	DefaultHRP = "thor"
	// thorCoinType is THORChain's SLIP-44 coin type: m/44'/931'/0'/0/0.
	thorCoinType = 931

	msgDepositTypeURL = "/types.MsgDeposit"
	pubKeyTypeURL     = "/cosmos.crypto.secp256k1.PubKey"
	signModeDirect    = 1
)

// Wallet is a single secp256k1 key with its THORChain address.
type Wallet struct {
	priv      *secp256k1.PrivateKey
	pubKey    []byte // 33-byte compressed
	addrBytes []byte // 20 bytes
	address   string
}

func newWallet(key []byte, hrp string) (*Wallet, error) {
	if len(key) != 32 {
		return nil, errors.New("private key must be 32 bytes")
	}
	var scalar secp256k1.ModNScalar
	if overflow := scalar.SetByteSlice(key); overflow || scalar.IsZero() {
		return nil, errors.New("private key is out of range")
	}
	priv := secp256k1.NewPrivateKey(&scalar)
	pub := priv.PubKey().SerializeCompressed()
	addrBytes := AddressBytes(pub)
	if hrp == "" {
		hrp = DefaultHRP
	}
	addr, err := Bech32Encode(hrp, addrBytes)
	if err != nil {
		return nil, err
	}
	return &Wallet{priv: priv, pubKey: pub, addrBytes: addrBytes, address: addr}, nil
}

// AddressBytes returns ripemd160(sha256(pubkey)), the Cosmos account address.
func AddressBytes(compressedPubKey []byte) []byte {
	sh := sha256.Sum256(compressedPubKey)
	rip := ripemd160.New()
	rip.Write(sh[:])
	return rip.Sum(nil)
}

// FromPrivateKeyHex loads a wallet from a 64-character hex private key.
func FromPrivateKeyHex(s, hrp string) (*Wallet, error) {
	key, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), "0x"))
	if err != nil {
		return nil, errors.New("private key is not valid hex")
	}
	return newWallet(key, hrp)
}

// FromMnemonic derives the wallet at m/44'/931'/0'/0/0 from a BIP-39 phrase.
// The phrase checksum is not verified (no word list is bundled), so compare
// the logged address with the one your wallet software shows.
func FromMnemonic(mnemonic, passphrase, hrp string) (*Wallet, error) {
	words := strings.Fields(strings.ToLower(mnemonic))
	if n := len(words); n < 12 || n > 24 || n%3 != 0 {
		return nil, fmt.Errorf("mnemonic must have 12, 15, 18, 21 or 24 words, got %d", n)
	}
	seed, err := pbkdf2.Key(sha512.New, strings.Join(words, " "), []byte("mnemonic"+passphrase), 2048, 64)
	if err != nil {
		return nil, err
	}
	key, err := derivePath(seed, []uint32{44 | hardened, thorCoinType | hardened, 0 | hardened, 0, 0})
	if err != nil {
		return nil, err
	}
	return newWallet(key, hrp)
}

// Generate creates a brand new random key and returns it with its hex encoding.
func Generate(hrp string) (*Wallet, string, error) {
	for {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, "", err
		}
		w, err := newWallet(key, hrp)
		if err != nil {
			continue // astronomically unlikely out-of-range key
		}
		return w, hex.EncodeToString(key), nil
	}
}

// Address is the bech32 THORChain address.
func (w *Wallet) Address() string { return w.address }

// PubKey is the 33-byte compressed public key.
func (w *Wallet) PubKey() []byte { return append([]byte(nil), w.pubKey...) }

// DeriveSecret returns a secret bound to this wallet and a purpose label,
// used for the quote-signing key so no extra secret has to be configured.
func (w *Wallet) DeriveSecret(purpose string) []byte {
	mac := hmac.New(sha256.New, w.priv.Serialize())
	mac.Write([]byte(purpose))
	return mac.Sum(nil)
}

const hardened = uint32(0x80000000)

func derivePath(seed []byte, path []uint32) ([]byte, error) {
	mac := hmac.New(sha512.New, []byte("Bitcoin seed"))
	mac.Write(seed)
	sum := mac.Sum(nil)
	key, chain := sum[:32], sum[32:]
	n := secp256k1.S256().N
	for _, idx := range path {
		var data []byte
		if idx&hardened != 0 {
			data = append([]byte{0}, key...)
		} else {
			var s secp256k1.ModNScalar
			s.SetByteSlice(key)
			data = secp256k1.NewPrivateKey(&s).PubKey().SerializeCompressed()
		}
		data = binary.BigEndian.AppendUint32(data, idx)
		mac := hmac.New(sha512.New, chain)
		mac.Write(data)
		sum := mac.Sum(nil)
		il := new(big.Int).SetBytes(sum[:32])
		if il.Cmp(n) >= 0 {
			return nil, errors.New("bip32: invalid child key")
		}
		child := il.Add(il, new(big.Int).SetBytes(key))
		child.Mod(child, n)
		if child.Sign() == 0 {
			return nil, errors.New("bip32: invalid child key")
		}
		key = child.FillBytes(make([]byte, 32))
		chain = sum[32:]
	}
	return key, nil
}

// TxParams describes a MsgDeposit transaction.
type TxParams struct {
	ChainID       string
	AccountNumber uint64
	Sequence      uint64
	GasLimit      uint64
	// Memo is the MsgDeposit memo (the THORChain instruction), not the Cosmos tx memo.
	Memo string
	// CoinAmount is the RUNE amount (1e8 units) attached to the deposit. Reference
	// memo registration attaches "0"; the fee is charged from the balance.
	CoinAmount string
	// TxMemo is the optional Cosmos-level transaction memo.
	TxMemo string
	// FeeDenom/FeeAmount optionally set an explicit fee coin. THORChain charges
	// its flat native fee regardless, so this is normally left empty.
	FeeDenom  string
	FeeAmount string
}

func encodeMsgDeposit(coinAmount, memo string, signer []byte) []byte {
	var asset pbuf
	asset.stringField(1, "THOR")
	asset.stringField(2, "RUNE")
	asset.stringField(3, "RUNE")
	var coin pbuf
	coin.bytesField(1, asset.b)
	coin.stringField(2, coinAmount)
	var msg pbuf
	msg.bytesField(1, coin.b)
	msg.stringField(2, memo)
	msg.bytesField(3, signer)
	return msg.b
}

func encodeAny(typeURL string, value []byte) []byte {
	var a pbuf
	a.stringField(1, typeURL)
	a.bytesField(2, value)
	return a.b
}

func encodeBody(msg []byte, txMemo string) []byte {
	var body pbuf
	body.bytesField(1, encodeAny(msgDepositTypeURL, msg))
	body.stringField(2, txMemo)
	return body.b
}

func encodeAuthInfo(pubKey []byte, p TxParams) []byte {
	var pk pbuf
	pk.bytesField(1, pubKey)
	var single pbuf
	single.uintField(1, signModeDirect)
	var modeInfo pbuf
	modeInfo.bytesField(1, single.b)
	var signer pbuf
	signer.bytesField(1, encodeAny(pubKeyTypeURL, pk.b))
	signer.bytesField(2, modeInfo.b)
	signer.uintField(3, p.Sequence)
	var fee pbuf
	if p.FeeAmount != "" {
		var c pbuf
		c.stringField(1, p.FeeDenom)
		c.stringField(2, p.FeeAmount)
		fee.bytesField(1, c.b)
	}
	fee.uintField(2, p.GasLimit)
	var auth pbuf
	auth.bytesField(1, signer.b)
	auth.rawBytesField(2, fee.b)
	return auth.b
}

func encodeSignDoc(body, authInfo []byte, chainID string, accountNumber uint64) []byte {
	var doc pbuf
	doc.bytesField(1, body)
	doc.bytesField(2, authInfo)
	doc.stringField(3, chainID)
	doc.uintField(4, accountNumber)
	return doc.b
}

func encodeTxRaw(body, authInfo, sig []byte) []byte {
	var raw pbuf
	raw.bytesField(1, body)
	raw.bytesField(2, authInfo)
	raw.bytesField(3, sig)
	return raw.b
}

// BuildDepositTx builds and signs (SIGN_MODE_DIRECT) a transaction carrying a
// single MsgDeposit and returns the TxRaw bytes ready for broadcasting.
func (w *Wallet) BuildDepositTx(p TxParams) ([]byte, error) {
	if p.ChainID == "" {
		return nil, errors.New("chain id is required")
	}
	if p.Memo == "" {
		return nil, errors.New("memo is required")
	}
	if p.CoinAmount == "" {
		p.CoinAmount = "0"
	}
	body := encodeBody(encodeMsgDeposit(p.CoinAmount, p.Memo, w.addrBytes), p.TxMemo)
	auth := encodeAuthInfo(w.pubKey, p)
	digest := sha256.Sum256(encodeSignDoc(body, auth, p.ChainID, p.AccountNumber))
	sig := ecdsa.Sign(w.priv, digest[:]) // RFC 6979, low-S
	r, s := sig.R(), sig.S()
	rb, sb := r.Bytes(), s.Bytes()
	return encodeTxRaw(body, auth, append(rb[:], sb[:]...)), nil
}

// TxHash is the transaction id THORChain reports for raw tx bytes.
func TxHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// DecodedTx is the subset of a MsgDeposit transaction this package understands.
type DecodedTx struct {
	Body, AuthInfo, Signature []byte
	TypeURL                   string
	Memo                      string
	CoinAmount                string
	Signer                    []byte
	PubKey                    []byte
	Sequence                  uint64
	GasLimit                  uint64
}

// DecodeDepositTx parses TxRaw bytes produced by BuildDepositTx (or any
// single-message MsgDeposit transaction). It is used by tests and the fake
// THORNode to check what was actually signed.
func DecodeDepositTx(raw []byte) (*DecodedTx, error) {
	top, err := parseFields(raw)
	if err != nil {
		return nil, err
	}
	out := &DecodedTx{}
	get := func(fs []pfield, n int) []byte { f, _ := firstField(fs, n); return f.data }
	out.Body, out.AuthInfo, out.Signature = get(top, 1), get(top, 2), get(top, 3)

	body, err := parseFields(out.Body)
	if err != nil {
		return nil, err
	}
	anyMsg, err := parseFields(get(body, 1))
	if err != nil {
		return nil, err
	}
	out.TypeURL = string(get(anyMsg, 1))
	msg, err := parseFields(get(anyMsg, 2))
	if err != nil {
		return nil, err
	}
	out.Memo = string(get(msg, 2))
	out.Signer = get(msg, 3)
	if coin, err := parseFields(get(msg, 1)); err == nil {
		out.CoinAmount = string(get(coin, 2))
	}

	auth, err := parseFields(out.AuthInfo)
	if err != nil {
		return nil, err
	}
	signer, err := parseFields(get(auth, 1))
	if err != nil {
		return nil, err
	}
	if pkAny, err := parseFields(get(signer, 1)); err == nil {
		if pk, err := parseFields(get(pkAny, 2)); err == nil {
			out.PubKey = get(pk, 1)
		}
	}
	if f, ok := firstField(signer, 3); ok {
		out.Sequence = f.varint
	}
	if fee, err := parseFields(get(auth, 2)); err == nil {
		if f, ok := firstField(fee, 2); ok {
			out.GasLimit = f.varint
		}
	}
	return out, nil
}

// VerifySignature checks the transaction signature for the given chain id and
// account number.
func (d *DecodedTx) VerifySignature(chainID string, accountNumber uint64) bool {
	if len(d.Signature) != 64 {
		return false
	}
	pub, err := secp256k1.ParsePubKey(d.PubKey)
	if err != nil {
		return false
	}
	var r, s secp256k1.ModNScalar
	if r.SetByteSlice(d.Signature[:32]) || s.SetByteSlice(d.Signature[32:]) {
		return false
	}
	digest := sha256.Sum256(encodeSignDoc(d.Body, d.AuthInfo, chainID, accountNumber))
	return ecdsa.NewSignature(&r, &s).Verify(digest[:], pub)
}
