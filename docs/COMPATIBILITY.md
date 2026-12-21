# 1Click compatibility

How each part of the 1Click API (OpenAPI 0.1.10, <https://1click.chaindefuser.com/docs/v0/openapi.yaml>)
maps onto THORChain in this service. The README covers the behavioural differences; this is the
field-level reference.

## Endpoints

| 1Click | Here | THORChain functionality behind it |
| --- | --- | --- |
| `GET /v0/tokens` | Implemented | `/thorchain/pools` (assets, prices), `/thorchain/network` (RUNE price) |
| `POST /v0/quote` | Implemented | `/thorchain/quote/swap` for pricing; a `MsgDeposit` with a `REFERENCE:` memo to register the swap; `/thorchain/memo/{hash}` to learn the reference; `/thorchain/inbound_addresses` for the vault address |
| `POST /v0/deposit/submit` | Implemented | `/thorchain/tx/status/{hash}` |
| `GET /v0/status` | Implemented | `/thorchain/memo/{asset}/{reference}` (which transaction used the reference), `/thorchain/tx/status/{hash}` (progress and outbounds), Midgard `/v2/actions` (refund reasons, late refunds) |
| `/v0/auth/*`, `/v0/account/*`, `/v0/any-input/withdrawals`, `/v0/generate-intent`, `/v0/submit-intent`, `/v0/orders*` | Not implemented (`404`) | No equivalent |

Authentication matches 1Click: `X-API-Key: <key>` or `Authorization: Bearer <key>` on quote,
status and submit; tokens is public. Keys are whatever is configured in `API_KEYS`.

Errors use 1Click's envelope: `{"message", "error", "statusCode", "timestamp", "path"}`.
Beyond 1Click's `400`/`401`/`404`, this service returns `503` when THORChain cannot serve the
request right now (chain halted, node unreachable, wallet empty).

## `GET /v0/tokens`

| Field | Source |
| --- | --- |
| `assetId` | The 1Click id when the asset has one (table in `internal/assets/aliases.json`), otherwise THORChain notation such as `GAIA.ATOM`. Both forms are accepted everywhere as input. |
| `decimals` | The asset's real on-chain precision (18 for ETH), not THORChain's internal 8. All amounts in the API use it. |
| `blockchain` | 1Click's chain name (`btc`, `eth`, `bsc`, …); `gaia` and `thor` for chains 1Click does not have. |
| `symbol`, `contractAddress`, `coingeckoId` | Pool asset name; contract and CoinGecko id from the alias table when known. |
| `price`, `priceUpdatedAt` | THORChain's pool price in USD (`asset_tor_price`) and the time it was read. |

Only pools in `Available` status are listed. Tokens whose precision cannot be established are
left out rather than guessed. The `ondoTokens` query parameter is ignored.

## `POST /v0/quote` request

| Field | Handling |
| --- | --- |
| `dry` | `true` prices the swap without registering anything; the response has no `depositAddress`, `depositMemo`, `deadline` or `timeWhenInactive`. |
| `swapType` | `EXACT_INPUT` supported. `FLEX_INPUT` treated as `EXACT_INPUT`. `EXACT_OUTPUT` approximated (see README). `ANY_INPUT` rejected. |
| `slippageTolerance` | Basis points, 0–5000. Becomes the absolute minimum output in the registered memo. |
| `originAsset`, `destinationAsset` | 1Click id or THORChain notation. Origin must be a chain's native coin. |
| `amount` | Smallest units of the origin asset (`EXACT_INPUT`) or destination asset (`EXACT_OUTPUT`). |
| `depositType`, `refundType`, `recipientType` | Must be `ORIGIN_CHAIN`, `ORIGIN_CHAIN`, `DESTINATION_CHAIN`. |
| `recipient` | Destination address; validated by THORChain. |
| `refundTo` | Written into the memo as the refund address; validated by THORChain. Applies only to deposits THORChain matched to the swap. |
| `deadline` | Must be at least `MIN_DEADLINE_WINDOW` (5 min) ahead. Capped so that it falls `DEADLINE_MARGIN` before the reference expires. |
| `depositMode` | Accepted (`SIMPLE`/`MEMO`); has no effect. |
| `appFees` | Summed and charged as the THORChain affiliate fee if `AFFILIATE` is configured; otherwise rejected. Recipients are ignored. |
| `referral`, `sessionId`, `connectedWallets`, `quoteWaitingTimeMs`, `insured`, `rebates`, `confidentiality`, `virtualChain*`, `customRecipientMsg` | Accepted and echoed back in `quoteRequest`; no effect. |

## `POST /v0/quote` response

| Field | Meaning here |
| --- | --- |
| `correlationId` | UUID of the quote; also accepted by `/v0/status` and `/v0/deposit/submit`. |
| `timestamp` | When the quote was created. |
| `signature` | `ed25519:<hex>` over SHA-256 of the JSON `{correlationId, timestamp, quoteRequest, quote}`. The public key is `quoteSigningKey` in `/healthz`. Not interchangeable with 1Click's signatures. |
| `quoteRequest` | The request body as received. |
| `quote.depositAddress` | THORChain's vault address for the origin chain. **Shared by all quotes.** |
| `quote.depositMemo` | `r:<reference>`. Identifies the swap in `/v0/status` and `/v0/deposit/submit`. Optional in the customer's transaction. |
| `quote.amountIn` | The exact amount the customer must send. Differs slightly from the requested amount because it carries the reference. |
| `quote.minAmountIn` | `EXACT_INPUT`: same as `amountIn`. `EXACT_OUTPUT`: the input needed at the current price, before the slippage buffer. |
| `quote.amountOut` | Expected output after all THORChain fees, for `amountIn`. |
| `quote.minAmountOut` | Output below which THORChain refunds instead of paying out. |
| `quote.deadline`, `quote.timeWhenInactive` | Pay-by time. Both hold the same value. |
| `quote.timeEstimate` | THORChain's estimate in seconds from deposit confirmation to payout. |
| `quote.refundFee` | THORChain's outbound fee on the origin chain, deducted from any refund. |
| `quote.withdrawFee` | THORChain's outbound fee on the destination chain, already deducted from `amountOut`. |
| `*Formatted`, `*Usd` | Decimal and USD renderings using the token's precision and current pool price. |

Issuing a non-dry quote waits for a THORChain block, so it takes several seconds (longer when
the reference has to be registered twice).

## Status mapping

| THORChain state | `status` |
| --- | --- |
| Reference registered, nothing received | `PENDING_DEPOSIT` |
| Hash reported via `/v0/deposit/submit`, not yet observed by THORChain | `KNOWN_DEPOSIT_TX` |
| Inbound observed; confirming, swapping, streaming, or outbound scheduled | `PROCESSING` |
| Outbound to the recipient signed (also when part was refunded) | `SUCCESS` |
| Only a refund outbound signed | `REFUNDED` |
| Reference expired with no deposit; or the deposit was executed under another reference; or THORChain finished without paying anything out | `FAILED` |
| – | `INCOMPLETE_DEPOSIT` is never returned |

`swapDetails`:

| Field | Source |
| --- | --- |
| `depositedAmount*`, `amountIn*` | The inbound amount THORChain observed. |
| `amountOut*` | Sum of outbounds to the recipient in the destination asset. |
| `originChainTxHashes` | The deposit, followed by any refund transaction. |
| `destinationChainTxHashes` | Outbound transactions to the recipient. |
| `refundedAmount*` | Sum of refund outbounds. |
| `refundReason` | THORChain's reason from Midgard when available, otherwise `DEPOSIT_NOT_MATCHED`, `DEPOSIT_MATCHED_ANOTHER_REFERENCE` or `PARTIAL_SWAP`. |
| `slippage` | Shortfall of `amountOut` against the quoted `amountOut`, in basis points (when the quoted amount was deposited). |
| `intentHashes`, `nearTxHashes` | Always empty arrays. |

Transaction hashes are formatted the way each chain's explorers expect (`0x…` lower-case for EVM
chains, lower-case hex for UTXO chains).

## `POST /v0/deposit/submit`

| Field | Handling |
| --- | --- |
| `txHash` | Any common form (`0x` prefix, either case). |
| `depositAddress` | The quote's deposit address. |
| `memo` | The quote's `depositMemo`. Needed whenever more than one swap shares the address. |
| `nearSenderAccount` | Ignored. |
| `correlationId` | Extension: selects the swap directly. |

A hash can be attached to one swap only. A transaction in a different asset than the quote's
origin asset is ignored.
