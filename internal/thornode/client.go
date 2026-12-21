// Package thornode is a small client for the THORNode REST API.
package thornode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIError is a non-2xx answer from THORNode.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("thornode: %s (http %d)", e.Message, e.Status) }

// IsNotFound reports whether err is THORNode saying the object does not exist.
// THORNode answers lookups of unknown objects with HTTP 400/404 and a
// "not found" message.
func IsNotFound(err error) bool {
	var api *APIError
	if !errors.As(err, &api) {
		return false
	}
	return api.Status == http.StatusNotFound || strings.Contains(strings.ToLower(api.Message), "not found")
}

// IsUpstream reports whether err is a transport failure or a 5xx/429 answer,
// as opposed to THORNode rejecting the request itself.
func IsUpstream(err error) bool {
	if err == nil {
		return false
	}
	var api *APIError
	if errors.As(err, &api) {
		return api.Status >= 500 || api.Status == http.StatusTooManyRequests
	}
	return true
}

// Client talks to one THORNode endpoint.
type Client struct {
	base string
	http *http.Client
}

// New creates a client for the given base URL (without the /thorchain suffix).
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout}}
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "thorswapapi")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("thornode: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("thornode: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Status: resp.StatusCode, Message: errorMessage(data)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("thornode: decoding %s: %w", path, err)
	}
	return nil
}

func errorMessage(data []byte) string {
	var e struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil {
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg != "" {
			// THORNode appends the gRPC status text to every message.
			return strings.TrimSuffix(msg, ": invalid request")
		}
	}
	s := strings.TrimSpace(string(data))
	if len(s) > 200 {
		s = s[:200]
	}
	if s == "" {
		s = "empty response"
	}
	return s
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// Pool is one liquidity pool.
type Pool struct {
	Asset         string `json:"asset"`
	Status        string `json:"status"`
	Decimals      int    `json:"decimals"`
	AssetTorPrice string `json:"asset_tor_price"`
	BalanceAsset  string `json:"balance_asset"`
	BalanceRune   string `json:"balance_rune"`
	TradingHalted bool   `json:"trading_halted"`
}

// Pools lists all pools.
func (c *Client) Pools(ctx context.Context) ([]Pool, error) {
	var out []Pool
	return out, c.get(ctx, "/thorchain/pools", &out)
}

// InboundAddress is the current vault address and state of one chain.
type InboundAddress struct {
	Chain                string `json:"chain"`
	Address              string `json:"address"`
	Router               string `json:"router"`
	Halted               bool   `json:"halted"`
	GlobalTradingPaused  bool   `json:"global_trading_paused"`
	ChainTradingPaused   bool   `json:"chain_trading_paused"`
	ChainLPActionsPaused bool   `json:"chain_lp_actions_paused"`
	OutboundFee          string `json:"outbound_fee"`
	DustThreshold        string `json:"dust_threshold"`
}

// InboundAddresses lists the vault address of every chain.
func (c *Client) InboundAddresses(ctx context.Context) ([]InboundAddress, error) {
	var out []InboundAddress
	return out, c.get(ctx, "/thorchain/inbound_addresses", &out)
}

// Mimir returns the node-operator overrides of network constants.
func (c *Client) Mimir(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	return out, c.get(ctx, "/thorchain/mimir", &out)
}

// Constants returns the built-in integer network constants.
func (c *Client) Constants(ctx context.Context) (map[string]int64, error) {
	var raw struct {
		Int64Values map[string]int64 `json:"int_64_values"`
	}
	if err := c.get(ctx, "/thorchain/constants", &raw); err != nil {
		return nil, err
	}
	return raw.Int64Values, nil
}

// Network holds the handful of network values the service needs.
type Network struct {
	NativeTxFeeRune string `json:"native_tx_fee_rune"`
	RunePriceInTor  string `json:"rune_price_in_tor"`
}

// Network returns network-level values such as the native fee and RUNE price.
func (c *Client) Network(ctx context.Context) (*Network, error) {
	var out Network
	return &out, c.get(ctx, "/thorchain/network", &out)
}

// Height returns the current THORChain block height.
func (c *Client) Height(ctx context.Context) (int64, error) {
	var out []struct {
		Thorchain int64 `json:"thorchain"`
	}
	if err := c.get(ctx, "/thorchain/lastblock", &out); err != nil {
		return 0, err
	}
	if len(out) == 0 {
		return 0, errors.New("thornode: empty lastblock response")
	}
	return out[0].Thorchain, nil
}

// QuoteParams are the inputs of a swap quote. Amount is in 1e8 units.
type QuoteParams struct {
	FromAsset, ToAsset string
	Amount             string
	Destination        string
	StreamingInterval  int
	StreamingQuantity  int
	Affiliate          string
	AffiliateBps       int
}

// QuoteFees is the fee breakdown of a quote, denominated in the target asset.
type QuoteFees struct {
	Asset       string `json:"asset"`
	Affiliate   string `json:"affiliate"`
	Outbound    string `json:"outbound"`
	Liquidity   string `json:"liquidity"`
	Total       string `json:"total"`
	SlippageBps int    `json:"slippage_bps"`
	TotalBps    int    `json:"total_bps"`
}

// Quote is a swap quote. Amounts are in 1e8 units.
type Quote struct {
	InboundAddress             string    `json:"inbound_address"`
	InboundConfirmationSeconds int64     `json:"inbound_confirmation_seconds"`
	OutboundDelaySeconds       int64     `json:"outbound_delay_seconds"`
	Fees                       QuoteFees `json:"fees"`
	Expiry                     int64     `json:"expiry"`
	DustThreshold              string    `json:"dust_threshold"`
	RecommendedMinAmountIn     string    `json:"recommended_min_amount_in"`
	ExpectedAmountOut          string    `json:"expected_amount_out"`
	StreamingSwapSeconds       int64     `json:"streaming_swap_seconds"`
	TotalSwapSeconds           int64     `json:"total_swap_seconds"`
}

// QuoteSwap asks THORNode to simulate a swap.
func (c *Client) QuoteSwap(ctx context.Context, p QuoteParams) (*Quote, error) {
	q := url.Values{}
	q.Set("from_asset", p.FromAsset)
	q.Set("to_asset", p.ToAsset)
	q.Set("amount", p.Amount)
	if p.Destination != "" {
		q.Set("destination", p.Destination)
	}
	if p.StreamingInterval > 0 {
		q.Set("streaming_interval", strconv.Itoa(p.StreamingInterval))
		q.Set("streaming_quantity", strconv.Itoa(p.StreamingQuantity))
	}
	if p.Affiliate != "" {
		q.Set("affiliate", p.Affiliate)
		q.Set("affiliate_bps", strconv.Itoa(p.AffiliateBps))
	}
	var out Quote
	if err := c.get(ctx, "/thorchain/quote/swap?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	if out.ExpectedAmountOut == "" {
		return nil, &APIError{Status: http.StatusBadGateway, Message: "quote response has no expected_amount_out"}
	}
	return &out, nil
}

// ReferenceMemo is a registered reference memo.
type ReferenceMemo struct {
	Asset            string   `json:"asset"`
	Memo             string   `json:"memo"`
	Reference        string   `json:"reference"`
	Height           string   `json:"height"`
	RegistrationHash string   `json:"registration_hash"`
	RegisteredBy     string   `json:"registered_by"`
	UsedByTxs        []string `json:"used_by_txs"`
}

// HeightInt is the registration height as a number.
func (r *ReferenceMemo) HeightInt() int64 { v, _ := strconv.ParseInt(r.Height, 10, 64); return v }

// ReferenceInt is the reference as a number.
func (r *ReferenceMemo) ReferenceInt() int64 { v, _ := strconv.ParseInt(r.Reference, 10, 64); return v }

// MemoByHash looks a reference memo up by its registration transaction hash.
func (c *Client) MemoByHash(ctx context.Context, hash string) (*ReferenceMemo, error) {
	var out ReferenceMemo
	return &out, c.get(ctx, "/thorchain/memo/"+url.PathEscape(hash), &out)
}

// MemoByReference looks a reference memo up by asset and reference number.
func (c *Client) MemoByReference(ctx context.Context, asset, reference string) (*ReferenceMemo, error) {
	var out ReferenceMemo
	return &out, c.get(ctx, "/thorchain/memo/"+url.PathEscape(asset)+"/"+url.PathEscape(reference), &out)
}

// Coin is an asset amount in 1e8 units.
type Coin struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

// Tx is a transaction as THORChain observed or produced it.
type Tx struct {
	ID          string `json:"id"`
	Chain       string `json:"chain"`
	FromAddress string `json:"from_address"`
	ToAddress   string `json:"to_address"`
	Coins       []Coin `json:"coins"`
	Memo        string `json:"memo"`
}

// PlannedOut is an outbound THORChain intends to send.
type PlannedOut struct {
	Chain     string `json:"chain"`
	ToAddress string `json:"to_address"`
	Coin      Coin   `json:"coin"`
	Refund    bool   `json:"refund"`
}

// Stage is one step of a transaction's life cycle; nil means "not reached".
type Stage struct {
	Started   *bool `json:"started"`
	Completed bool  `json:"completed"`
}

// TxStatus is THORNode's view of an inbound transaction's progress.
type TxStatus struct {
	Tx            *Tx          `json:"tx"`
	PlannedOutTxs []PlannedOut `json:"planned_out_txs"`
	OutTxs        []Tx         `json:"out_txs"`
	Stages        struct {
		InboundObserved  *Stage `json:"inbound_observed"`
		InboundFinalised *Stage `json:"inbound_finalised"`
		SwapStatus       *struct {
			Pending bool `json:"pending"`
		} `json:"swap_status"`
		SwapFinalised  *Stage `json:"swap_finalised"`
		OutboundSigned *Stage `json:"outbound_signed"`
	} `json:"stages"`
}

// Observed reports whether THORChain has seen the inbound transaction at all.
func (s *TxStatus) Observed() bool { return s != nil && s.Tx != nil && s.Tx.ID != "" }

// TxStatus fetches the progress of an inbound transaction. An unknown hash
// yields a status for which Observed() is false, not an error.
func (c *Client) TxStatus(ctx context.Context, hash string) (*TxStatus, error) {
	var out TxStatus
	if err := c.get(ctx, "/thorchain/tx/status/"+url.PathEscape(hash), &out); err != nil {
		if IsNotFound(err) {
			return &TxStatus{}, nil
		}
		return nil, err
	}
	return &out, nil
}

// Account is a Cosmos account's signing state.
type Account struct {
	AccountNumber uint64
	Sequence      uint64
}

// ErrAccountNotFound means the address has never received funds.
var ErrAccountNotFound = errors.New("thornode: account not found (the wallet has never been funded)")

// Account fetches the account number and sequence needed for signing.
func (c *Client) Account(ctx context.Context, address string) (*Account, error) {
	var raw struct {
		Account struct {
			AccountNumber string `json:"account_number"`
			Sequence      string `json:"sequence"`
		} `json:"account"`
	}
	if err := c.get(ctx, "/cosmos/auth/v1beta1/accounts/"+url.PathEscape(address), &raw); err != nil {
		if IsNotFound(err) {
			return nil, ErrAccountNotFound
		}
		return nil, err
	}
	an, err1 := strconv.ParseUint(raw.Account.AccountNumber, 10, 64)
	seq, err2 := strconv.ParseUint(raw.Account.Sequence, 10, 64)
	if err1 != nil || err2 != nil {
		return nil, errors.New("thornode: unexpected account response")
	}
	return &Account{AccountNumber: an, Sequence: seq}, nil
}

// RuneBalance returns the address's RUNE balance in 1e8 units.
func (c *Client) RuneBalance(ctx context.Context, address string) (string, error) {
	var raw struct {
		Balances []struct {
			Denom  string `json:"denom"`
			Amount string `json:"amount"`
		} `json:"balances"`
	}
	if err := c.get(ctx, "/cosmos/bank/v1beta1/balances/"+url.PathEscape(address), &raw); err != nil {
		return "", err
	}
	for _, b := range raw.Balances {
		if b.Denom == "rune" {
			return b.Amount, nil
		}
	}
	return "0", nil
}

// BroadcastError is a transaction rejected by the node's mempool checks.
type BroadcastError struct {
	Code      uint32
	Codespace string
	RawLog    string
}

func (e *BroadcastError) Error() string {
	return fmt.Sprintf("thornode: transaction rejected (%s code %d): %s", e.Codespace, e.Code, e.RawLog)
}

// SequenceMismatch reports whether the rejection was a stale account sequence.
func (e *BroadcastError) SequenceMismatch() bool {
	return (e.Codespace == "sdk" && e.Code == 32) || strings.Contains(e.RawLog, "account sequence mismatch")
}

// Broadcast submits signed transaction bytes and returns the transaction hash.
// It returns once the node has accepted the transaction into its mempool.
func (c *Client) Broadcast(ctx context.Context, txBytes []byte) (string, error) {
	req := map[string]string{"tx_bytes": base64.StdEncoding.EncodeToString(txBytes), "mode": "BROADCAST_MODE_SYNC"}
	var raw struct {
		TxResponse struct {
			TxHash    string `json:"txhash"`
			Code      uint32 `json:"code"`
			Codespace string `json:"codespace"`
			RawLog    string `json:"raw_log"`
		} `json:"tx_response"`
	}
	if err := c.do(ctx, http.MethodPost, "/cosmos/tx/v1beta1/txs", req, &raw); err != nil {
		return "", err
	}
	if raw.TxResponse.Code != 0 {
		return "", &BroadcastError{Code: raw.TxResponse.Code, Codespace: raw.TxResponse.Codespace, RawLog: raw.TxResponse.RawLog}
	}
	return strings.ToUpper(raw.TxResponse.TxHash), nil
}

// TxResult is the execution result of a native THORChain transaction.
type TxResult struct {
	Found  bool
	Code   uint32
	RawLog string
}

// NativeTx looks up a native THORChain transaction by hash. It is used to
// find out why a registration transaction failed after being broadcast.
func (c *Client) NativeTx(ctx context.Context, hash string) (*TxResult, error) {
	var raw struct {
		TxResponse struct {
			Code   uint32 `json:"code"`
			RawLog string `json:"raw_log"`
		} `json:"tx_response"`
	}
	if err := c.get(ctx, "/cosmos/tx/v1beta1/txs/"+url.PathEscape(hash), &raw); err != nil {
		if IsNotFound(err) {
			return &TxResult{}, nil
		}
		return nil, err
	}
	return &TxResult{Found: true, Code: raw.TxResponse.Code, RawLog: raw.TxResponse.RawLog}, nil
}
