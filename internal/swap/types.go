// Package swap implements the service logic: quoting, reference memo
// registration, deposit monitoring and settlement tracking.
package swap

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// Error is a failure that should be reported to the API client as-is.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func badRequest(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

func unavailable(format string, args ...any) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Message: fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) *Error {
	return &Error{Status: http.StatusNotFound, Message: fmt.Sprintf(format, args...)}
}

// The types below mirror the 1Click OpenAPI schemas (v0.1.10) field for field.

// AppFee is a 1Click application fee entry.
type AppFee struct {
	Recipient string  `json:"recipient"`
	Fee       float64 `json:"fee"`
}

// QuoteRequest is the body of POST /v0/quote. Fields that have no THORChain
// equivalent are accepted and echoed back but otherwise ignored.
type QuoteRequest struct {
	Dry               *bool    `json:"dry"`
	DepositMode       string   `json:"depositMode"`
	SwapType          string   `json:"swapType"`
	SlippageTolerance *float64 `json:"slippageTolerance"`
	OriginAsset       string   `json:"originAsset"`
	DepositType       string   `json:"depositType"`
	DestinationAsset  string   `json:"destinationAsset"`
	Amount            string   `json:"amount"`
	RefundTo          string   `json:"refundTo"`
	RefundType        string   `json:"refundType"`
	Recipient         string   `json:"recipient"`
	RecipientType     string   `json:"recipientType"`
	Deadline          string   `json:"deadline"`
	Referral          string   `json:"referral"`
	AppFees           []AppFee `json:"appFees"`
}

// Quote is the quote part of a QuoteResponse.
type Quote struct {
	DepositAddress     string `json:"depositAddress,omitempty"`
	DepositMemo        string `json:"depositMemo,omitempty"`
	AmountIn           string `json:"amountIn"`
	AmountInFormatted  string `json:"amountInFormatted"`
	AmountInUsd        string `json:"amountInUsd"`
	MinAmountIn        string `json:"minAmountIn"`
	AmountOut          string `json:"amountOut"`
	AmountOutFormatted string `json:"amountOutFormatted"`
	AmountOutUsd       string `json:"amountOutUsd"`
	MinAmountOut       string `json:"minAmountOut"`
	Deadline           string `json:"deadline,omitempty"`
	TimeWhenInactive   string `json:"timeWhenInactive,omitempty"`
	TimeEstimate       int64  `json:"timeEstimate"`
	RefundFee          string `json:"refundFee,omitempty"`
	WithdrawFee        string `json:"withdrawFee,omitempty"`
}

// QuoteResponse is the answer of POST /v0/quote.
type QuoteResponse struct {
	CorrelationID string          `json:"correlationId"`
	Timestamp     string          `json:"timestamp"`
	Signature     string          `json:"signature"`
	QuoteRequest  json.RawMessage `json:"quoteRequest"`
	Quote         Quote           `json:"quote"`
}

// TransactionDetails is a transaction hash with its explorer link.
type TransactionDetails struct {
	Hash        string `json:"hash"`
	ExplorerURL string `json:"explorerUrl"`
}

// SwapDetails describes what actually happened to a swap.
type SwapDetails struct {
	IntentHashes             []string             `json:"intentHashes"`
	NearTxHashes             []string             `json:"nearTxHashes"`
	AmountIn                 string               `json:"amountIn,omitempty"`
	AmountInFormatted        string               `json:"amountInFormatted,omitempty"`
	AmountInUsd              string               `json:"amountInUsd,omitempty"`
	AmountOut                string               `json:"amountOut,omitempty"`
	AmountOutFormatted       string               `json:"amountOutFormatted,omitempty"`
	AmountOutUsd             string               `json:"amountOutUsd,omitempty"`
	Slippage                 *int64               `json:"slippage,omitempty"`
	OriginChainTxHashes      []TransactionDetails `json:"originChainTxHashes"`
	DestinationChainTxHashes []TransactionDetails `json:"destinationChainTxHashes"`
	RefundedAmount           string               `json:"refundedAmount,omitempty"`
	RefundedAmountFormatted  string               `json:"refundedAmountFormatted,omitempty"`
	RefundedAmountUsd        string               `json:"refundedAmountUsd,omitempty"`
	RefundReason             string               `json:"refundReason,omitempty"`
	DepositedAmount          string               `json:"depositedAmount,omitempty"`
	DepositedAmountFormatted string               `json:"depositedAmountFormatted,omitempty"`
	DepositedAmountUsd       string               `json:"depositedAmountUsd,omitempty"`
	WithdrawFee              string               `json:"withdrawFee,omitempty"`
	Referral                 string               `json:"referral,omitempty"`
}

func emptyDetails() SwapDetails {
	return SwapDetails{
		IntentHashes:             []string{},
		NearTxHashes:             []string{},
		OriginChainTxHashes:      []TransactionDetails{},
		DestinationChainTxHashes: []TransactionDetails{},
	}
}

// StatusResponse is the answer of GET /v0/status and POST /v0/deposit/submit.
type StatusResponse struct {
	CorrelationID string          `json:"correlationId"`
	QuoteResponse json.RawMessage `json:"quoteResponse"`
	Status        string          `json:"status"`
	UpdatedAt     string          `json:"updatedAt"`
	SwapDetails   SwapDetails     `json:"swapDetails"`
}

// Token is one entry of GET /v0/tokens.
type Token struct {
	AssetID         string  `json:"assetId"`
	Decimals        int     `json:"decimals"`
	Blockchain      string  `json:"blockchain"`
	Symbol          string  `json:"symbol"`
	Price           float64 `json:"price"`
	PriceUpdatedAt  string  `json:"priceUpdatedAt"`
	ContractAddress string  `json:"contractAddress,omitempty"`
	CoingeckoID     string  `json:"coingeckoId,omitempty"`
}

// Refund reasons reported in SwapDetails.refundReason for cases THORChain
// does not describe itself.
const (
	// ReasonUnmatchedDeposit: the deposit did not carry this quote's reference
	// (wrong amount, or it arrived after the reference expired), so THORChain
	// could not tell what to do with it and returned it to the sender.
	ReasonUnmatchedDeposit = "DEPOSIT_NOT_MATCHED"
	// ReasonForeignReference: the deposit amount happened to carry a different,
	// live reference and was executed under that registration instead.
	ReasonForeignReference = "DEPOSIT_MATCHED_ANOTHER_REFERENCE"
)
