// Package midgard is a small client for the Midgard indexer API. Midgard is
// used for settlement detail (refund reasons) and for spotting deposits that
// THORChain refunded because they arrived late; THORNode stays the source of
// truth, so the service keeps working when Midgard is unavailable.
package midgard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one Midgard endpoint.
type Client struct {
	base string
	http *http.Client
}

// New creates a client for the given base URL (without the /v2 suffix).
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout}}
}

// Coin is an asset amount in 1e8 units.
type Coin struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

// Leg is one side (in or out) of an action.
type Leg struct {
	Address string `json:"address"`
	Coins   []Coin `json:"coins"`
	TxID    string `json:"txID"`
}

// Action is one indexed THORChain action.
type Action struct {
	Date     string `json:"date"` // unix nanoseconds
	Height   string `json:"height"`
	Type     string `json:"type"`   // swap, refund, ...
	Status   string `json:"status"` // success, pending
	In       []Leg  `json:"in"`
	Out      []Leg  `json:"out"`
	Metadata struct {
		Refund *struct {
			Reason string `json:"reason"`
			Memo   string `json:"memo"`
		} `json:"refund"`
		Swap *struct {
			Memo string `json:"memo"`
		} `json:"swap"`
	} `json:"metadata"`
}

// Time is the action's timestamp.
func (a *Action) Time() time.Time {
	ns, _ := strconv.ParseInt(a.Date, 10, 64)
	return time.Unix(0, ns)
}

// RefundReason returns the refund reason if the action is a refund.
func (a *Action) RefundReason() string {
	if a.Metadata.Refund != nil {
		return a.Metadata.Refund.Reason
	}
	return ""
}

func (c *Client) actions(ctx context.Context, q url.Values) ([]Action, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v2/actions?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "thorswapapi")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("midgard: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("midgard: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("midgard: http %d", resp.StatusCode)
	}
	var out struct {
		Actions []Action `json:"actions"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("midgard: %w", err)
	}
	return out.Actions, nil
}

// ActionsByTx returns the actions triggered by an inbound transaction.
func (c *Client) ActionsByTx(ctx context.Context, txID string) ([]Action, error) {
	return c.actions(ctx, url.Values{"txid": {txID}})
}

// RecentRefunds returns the most recent refund actions for an asset.
func (c *Client) RecentRefunds(ctx context.Context, asset string, limit int) ([]Action, error) {
	return c.actions(ctx, url.Values{"type": {"refund"}, "asset": {asset}, "limit": {strconv.Itoa(limit)}})
}
