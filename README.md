<p align="center">
  <a href="https://thorchain.org"><img src="assets/thorchain.svg" width="88" height="88" alt="THORChain"></a>
</p>

<h1 align="center">THORSwap API</h1>

<p align="center"><b>Built on <a href="https://thorchain.org">THORChain</a>.</b> Native cross-chain swaps, no wrapped assets, no custody.</p>

<p align="center">
  <a href="https://github.com/thorchain">THORChain on GitHub</a> ·
  <a href="https://gitlab.com/thorchain/thornode">THORNode source</a> ·
  <a href="https://dev.thorchain.org">THORChain developer docs</a>
</p>

> [!CAUTION]
> **Experimental software that moves real money. Use it at your own risk.**
> It has not been audited, and **no real funded swap has been run through it yet**: it is tested
> against a simulated THORChain and against mainnet for reads, quotes and transaction simulation
> only. A bug here, or a mistake in how you run it, can lose funds permanently. It comes with no
> warranty of any kind (see [LICENSE](LICENSE)).

> [!WARNING]
> **Customers must send the exact amount, to the exact address, in time.**
> - The swap is identified only by the last digits of the amount. A different amount is not
>   matched to the swap: THORChain sends it back to the **sending address** (not `refundTo`),
>   minus a network fee. Paying from an exchange account can make that refund hard to recover.
> - An amount that happens to end in someone else's live reference is swapped under **their**
>   instructions and is not refunded.
> - A payment more than about six hours after the quote is refunded the same way. Never reuse a
>   deposit address or amount from an old quote: vault addresses rotate.
> - Always charge `quote.amountIn`, never the amount you requested.

> [!WARNING]
> **Not a full replacement for 1Click.** Deposit addresses are shared between quotes, only a
> chain's native coin can be deposited (no USDT/USDC deposits), and Bitcoin amounts are adjusted
> by up to ±0.0005 BTC, which rules out small BTC payments. Read
> [What differs from 1Click](#what-differs-from-1click) before integrating.

> [!WARNING]
> **You are the operator.** The service holds a hot-wallet key and spends RUNE on every quote.
> There is no built-in rate limit or spending cap, and with `API_KEYS` unset the API is open to
> anyone who can reach it. Keep only a small RUNE balance in the wallet, set `API_KEYS`, and do
> not expose the port directly to the internet. THORChain can halt chains or trading at any
> time; swaps in flight are then delayed or refunded.

> [!NOTE]
> Independent project. Not operated, audited or endorsed by the THORChain or THORSwap teams, or
> by NEAR. Swaps are executed by the [THORChain](https://github.com/thorchain) network; this
> repository is only an API in front of it. Operating a swap service may be regulated where you
> are; that is yours to check.

An open-source, self-hosted alternative to NEAR Intents'
[1Click](https://docs.near-intents.org/near-intents/integration/distribution-channels/1click-api)
swap API, built on [THORChain](https://thorchain.org).

Give it two assets, an amount and a destination address; it returns a deposit address and an
exact amount to pay. The customer sends a plain transfer from any wallet, THORChain swaps it
natively across chains, and the recipient is paid on the destination chain. No wrapped assets,
no bridge, no account, and no third party holding the funds or the API keys.

It speaks 1Click's routes and JSON, so a client written against 1Click can be pointed at it by
changing the base URL, subject to the [differences below](#what-differs-from-1click).

| Method | Endpoint             | Purpose                                 |
| ------ | -------------------- | --------------------------------------- |
| GET    | `/v0/tokens`         | Supported tokens and networks           |
| POST   | `/v0/quote`          | Generate an executable swap quote       |
| POST   | `/v0/deposit/submit` | Submit a deposit transaction hash       |
| GET    | `/v0/status`         | Check swap or refund status             |
| GET    | `/healthz`           | Upstream, database and wallet health    |

One Go binary, one SQLite file, one Docker container. No Redis, no queue, no other services.
It is **non-custodial**: customer funds go straight from the customer's wallet to THORChain's
vault and from the vault to the recipient. The service's own wallet only pays for swap
registrations.

## How it compares with 1Click

| | 1Click (NEAR Intents) | THORSwap API |
| --- | --- | --- |
| Who runs it | Hosted service, partner API keys | You do: one container |
| Settlement | NEAR Intents solvers | THORChain liquidity pools, native assets |
| Deposit goes to | An address the service controls | THORChain's vault directly; this service never holds funds |
| Deposit address | Unique per quote | Shared vault; the swap is identified by the amount |
| Deposit amount | Any (with `FLEX_INPUT`) | Exactly `quote.amountIn` |
| Deposit assets | Native coins and tokens | Native coins only (tokens as destination) |
| Coverage | 235 tokens listed (Dec 2026) | ~36 assets on 13 chains |
| Cost | The service's fees | THORChain swap fees plus ~0.04 RUNE per issued quote |
| Source | Hosted API | MIT, this repository |

The trade is control and non-custody for a less forgiving deposit step and narrower coverage.
[What differs from 1Click](#what-differs-from-1click) spells out what that means for a client.

## How it works

THORChain normally needs a memo on the deposit transaction to know what to do with it. Most
customers' wallets cannot attach one. THORChain's *reference memos* ("memoless swaps") solve
this: the swap instruction is registered on THORChain ahead of time, THORChain assigns it a
five-digit reference, and a plain transfer whose **amount ends in those five digits** is matched
to it.

```
client                    THORSwap API                      THORChain
  |  POST /v0/quote            |                                |
  |--------------------------->|  price the swap                |
  |                            |------------------------------->|
  |                            |  register "REFERENCE:BTC.BTC:  |
  |                            |   =:LTC.LTC:<to>/<refund>:<min>"|
  |                            |------------------------------->|  assigns reference 31573
  |  depositAddress = vault    |<-------------------------------|
  |  amountIn = 0.05031573 BTC |                                |
  |<---------------------------|                                |
  |                                                             |
  |  customer sends exactly 0.05031573 BTC to the vault ------->|  amount ends in 31573:
  |                                                             |  run the registered swap
  |  GET /v0/status            |  poll reference + tx status    |
  |--------------------------->|------------------------------->|
  |  PROCESSING ... SUCCESS    |                                |  pays the recipient
```

So the customer still only needs **an address and an amount**. The amount is the identifier.

## Quick start

```sh
cp .env.example .env

# 1. Create the registration wallet and put the printed key in .env
docker compose run --rm thorswapapi keygen

# 2. Send some RUNE to the printed address (each issued quote costs about 0.04 RUNE)

# 3. Set API_KEYS in .env, then start
docker compose up -d
curl localhost:8080/healthz
```

Without a wallet the service still starts and answers `dry: true` quotes, which is enough to
evaluate pricing and compatibility.

```sh
# What can be swapped
curl localhost:8080/v0/tokens

# Quote: 0.05 BTC to LTC
curl -X POST localhost:8080/v0/quote -H 'X-API-Key: <key>' -H 'Content-Type: application/json' -d '{
  "dry": false,
  "swapType": "EXACT_INPUT",
  "slippageTolerance": 100,
  "originAsset": "nep141:btc.omft.near",
  "depositType": "ORIGIN_CHAIN",
  "destinationAsset": "nep141:ltc.omft.near",
  "amount": "5000000",
  "refundTo": "bc1q...",
  "refundType": "ORIGIN_CHAIN",
  "recipient": "ltc1q...",
  "recipientType": "DESTINATION_CHAIN",
  "deadline": "2030-01-01T00:00:00Z"
}'

# Status: pass the depositMemo from the quote
curl 'localhost:8080/v0/status?depositAddress=bc1q...&depositMemo=r:31573' -H 'X-API-Key: <key>'
```

Asset ids can be 1Click ids (`nep141:btc.omft.near`) or THORChain notation (`BTC.BTC`); both are
always accepted.

## What differs from 1Click

These are consequences of how THORChain works, not gaps that more code would close. Each one is
something a client has to be aware of.

### 1. The deposit address is shared; `depositMemo` identifies the swap

1Click gives every quote its own address. THORChain has one vault address per chain, shared by
every swap (and by every EVM chain). Two things follow:

- **Quotes include `depositMemo`** (for example `r:31573`), which carries the swap reference.
  1Click's contract is that when a quote has a `depositMemo`, the client passes it back to
  `/v0/status` and `/v0/deposit/submit`. A client that already does this needs no change.
- **`/v0/status?depositAddress=…` on its own** only works while a single swap uses that address.
  As soon as there are several it returns `400` asking for `depositMemo`, rather than guess and
  report someone else's payment. `?correlationId=…` is accepted as an alternative.

The customer does **not** have to put the memo in their transaction; the amount is enough. A
wallet that can attach a memo may send `r:31573` and then any amount is accepted (this is
THORChain's documented behaviour; it has not been exercised through this service).

Set `INCLUDE_DEPOSIT_MEMO=false` if your UI would show the memo to customers as mandatory.

### 2. `amountIn` is not exactly what you asked for

The reference has to sit in the last five digits of the amount, so the service picks the payable
amount nearest to the requested one that ends in the reference. **Always charge the customer
`quote.amountIn`, not the amount you sent in the request.**

How far the amount can move depends on the asset, because the five digits are counted in units
of 1e-8 of a coin (or the coin's own smallest unit if it has fewer than 8 decimals):

| Origin asset                         | Spacing of payable amounts | Max adjustment (`EXACT_INPUT`) | Smallest accepted amount (default) |
| ------------------------------------ | -------------------------- | ------------------------------ | ---------------------------------- |
| BTC, BCH, LTC, DOGE, ZEC             | 0.001 coin                 | ±0.0005 coin                   | 0.01 coin                          |
| ETH, BNB, AVAX, SOL (and BASE ETH)   | 0.001 coin                 | ±0.0005 coin                   | 0.01 coin                          |
| ATOM, TRX, XRP                       | 0.1 coin                   | ±0.05 coin                     | 1 coin                             |

For most assets that is cents. **For BTC it is not**: 0.0005 BTC is roughly $20 at current
prices, which makes memoless BTC unsuitable for small payments. Requests where the adjustment
would exceed `MAX_AMOUNT_DEVIATION_BPS` (default 5%) are rejected with a message stating the
minimum, which is where the last column comes from. With `EXACT_OUTPUT` the amount is always
rounded *up*, so the adjustment is up to one full spacing and the minimums double.

### 3. Only a chain's native coin can be deposited

THORChain observes plain transfers of BTC, ETH, LTC and so on, but tokens (USDT, USDC, …) must be
sent through its router contract with a memo, which defeats the purpose. Tokens are therefore
listed and usable as **destination** assets only. `ALLOW_TOKEN_ORIGINS=true` lifts the check for
networks where direct token deposits are enabled; THORChain mainnet is not one of them today.

### 4. Wrong amounts and late payments

A deposit is matched purely by its amount, so:

| What the customer does | What THORChain does | What `/v0/status` reports |
| --- | --- | --- |
| Pays the exact amount in time | Runs the swap | `PROCESSING` → `SUCCESS` |
| Pays the exact amount, price has moved beyond `slippageTolerance` | Refunds to `refundTo` | `REFUNDED`, with THORChain's reason |
| Pays after the quote `deadline` but within ~6 hours | Still runs the swap at the quoted minimum (or refunds if the price moved) | `SUCCESS` / `REFUNDED` |
| Pays more than ~6 hours later (reference expired) | Refunds to the **sender** | `FAILED`, then `REFUNDED` once the refund is found by its amount in Midgard |
| Pays a different amount | Refunds to the **sender** | Stays `PENDING_DEPOSIT` unless the hash is reported via `/v0/deposit/submit`, then `REFUNDED` (`refundReason: DEPOSIT_NOT_MATCHED`) |
| Pays an amount that happens to end in someone else's live reference | Runs *their* swap | `FAILED` (`refundReason: DEPOSIT_MATCHED_ANOTHER_REFERENCE`) once the hash is reported |
| Pays the same quote twice | Second payment is refunded to the sender | Not tracked (the swap is already `SUCCESS`) |

Notes:

- Refunds cost THORChain's outbound fee, and unmatched deposits go back to the address that sent
  them, **not** to `refundTo` (THORChain never saw the instruction naming it). Customers paying
  from an exchange account should be warned.
- `INCOMPLETE_DEPOSIT` is never returned. There is no topping up: a short payment is simply a
  wrong amount.
- A wrong-amount deposit is invisible to the service unless the client reports the transaction
  hash. Call `/v0/deposit/submit` whenever you have the hash.
- `FAILED` after expiry is not final for 24 hours (`LATE_DEPOSIT_GRACE`): it turns into
  `REFUNDED` if a late payment is found.
- THORChain's own record of which transaction used the reference always wins. A `REFUNDED` or
  `FAILED` that came from a reported hash which did *not* use the reference stays open until the
  reference expires, and becomes `SUCCESS` if the customer then pays the right amount.
- If two open swaps ever end up with the same address and reference (possible across EVM
  chains, which share one vault address; the service re-registers to avoid it), `/v0/status`
  asks for `correlationId` instead of picking one.

### 5. `EXACT_OUTPUT` is approximated

THORChain cannot swap *to* an exact amount. The service finds the input that yields the requested
output at the current price, adds `slippageTolerance` on top as a buffer (as 1Click does), and
registers the requested output as the hard minimum. The recipient gets **at least** the requested
amount or the deposit is refunded; any unused buffer arrives as extra output instead of being
refunded to the customer.

### 6. Fees

1Click `appFees` name NEAR Intents accounts, which do not exist here. If `AFFILIATE` is
configured, the sum of `appFees` is charged as a THORChain affiliate fee paid to that affiliate;
if not, requests carrying `appFees` are rejected rather than silently dropping your fee.

### 7. Everything else

`depositType`, `refundType` and `recipientType` must be `ORIGIN_CHAIN` / `ORIGIN_CHAIN` /
`DESTINATION_CHAIN`. `ANY_INPUT`, the Intents and Confidential Intents rails, limit orders,
balances and the auth endpoints are not implemented. `FLEX_INPUT` is treated as `EXACT_INPUT`.
A field-by-field mapping is in [docs/COMPATIBILITY.md](docs/COMPATIBILITY.md).

## Configuration

All settings are environment variables; see [.env.example](.env.example).

| Variable | Default | Meaning |
| --- | --- | --- |
| `THOR_PRIVATE_KEY` / `THOR_MNEMONIC` | – | Registration wallet (hex key, or BIP-39 phrase at `m/44'/931'/0'/0/0`). Without it only dry quotes work. |
| `API_KEYS` | – | Comma-separated keys accepted as `X-API-Key` or `Authorization: Bearer`. Empty leaves the API open. |
| `THORNODE_URL`, `MIDGARD_URL` | Liquify public gateway | Upstream endpoints. |
| `AFFILIATE`, `AFFILIATE_BPS` | –, `0` | THORName or address receiving the affiliate fee, and the default fee. |
| `STREAMING_INTERVAL`, `STREAMING_QUANTITY` | `1`, `0` | Streaming swap settings (`0` quantity lets THORChain choose). Interval `0` disables streaming. |
| `ALLOWED_ORIGIN_ASSETS`, `ALLOWED_DESTINATION_ASSETS` | all | Restrict the pairs offered, e.g. to a single pair while piloting. |
| `ALLOW_TOKEN_ORIGINS` | `false` | Allow tokens as origin assets (see above). |
| `ONECLICK_ASSET_IDS` | `true` | List assets under their 1Click ids where one exists. |
| `INCLUDE_DEPOSIT_MEMO` | `true` | Return the reference as `depositMemo`. |
| `MAX_AMOUNT_DEVIATION_BPS` | `500` | Largest share of the amount the reference adjustment may be. |
| `MAX_LIMIT_DRIFT_BPS` | `10` | How far the registered price limit may be off before re-registering. |
| `MAX_REGISTRATIONS_PER_QUOTE` | `3` | Cap on registrations (RUNE) spent on one quote. |
| `DEADLINE_MARGIN` | `30m` | Safety gap between the quote deadline and the reference's expiry. |
| `LATE_DEPOSIT_GRACE` | `24h` | How long an expired swap is still watched for a late payment. |
| `POLL_INTERVAL` | `10s` | Monitoring cadence. |
| `LISTEN_ADDR`, `DATABASE_PATH`, `LOG_LEVEL` | `:8080`, `./data/thorswap.db`, `info` | Server settings. |

## Operating it

- **Wallet.** Each non-dry quote costs THORChain's transaction fee plus the registration fee,
  about 0.04 RUNE in total, whether or not the customer pays. `/healthz` reports the balance and
  `canIssueQuotes`. The wallet never holds customer funds, so keep only a small float in it. Use
  dry quotes for price previews and only request a real quote at checkout.
- **Protect the API.** Anyone who can call `/v0/quote` can drain the wallet a few cents at a
  time, and there is no built-in rate limit or spending budget. Set `API_KEYS`, and keep the port
  private or behind a rate-limiting proxy. API keys are equals: there is no per-key isolation, so
  any key holder can look up or report a hash against any swap.
- **Interrupted quotes.** If the process dies between registering a swap and storing it, the
  registration fee is spent and the quote is lost (the client gets an error and asks again).
- **Upstream.** The defaults point at a free public gateway, fine for trying things out. For
  production use your own THORNode/Midgard or a paid endpoint: the monitor makes one request per
  open swap per `POLL_INTERVAL`. THORNode is the source of truth; Midgard only adds refund
  reasons and late-payment detection, and the service keeps working without it.
- **Data.** Everything is in the SQLite file under `/data`. The service can be stopped at any
  point; on restart it resumes monitoring from the database. Back the file up like any database.
- **Halts.** THORChain pauses individual chains from time to time. Quotes for a halted chain
  return `503` with the reason.
- **Vault rotation.** THORChain rotates its vault addresses every few days. Deposits to the
  outgoing vault keep being honoured during the handover, and quotes live at most ~5.5 hours,
  but never reuse a `depositAddress` from an old quote.

## Development

You need Go 1.26+ or just Docker: the Makefile runs Go in a container when none is installed.

```sh
make test               # unit tests + end-to-end tests against a simulated THORChain
make docker             # build the image
go run ./cmd/thorswapapi serve
```

- `internal/memoless` – the amount/reference arithmetic.
- `internal/wallet` – key derivation and the one transaction type the service signs
  (hand-encoded, no Cosmos SDK).
- `internal/swap` – quoting, registration, monitoring and status mapping.
- `internal/api` – HTTP layer in 1Click's shapes.
- `internal/thornode`, `internal/midgard` – upstream clients.
- `internal/testutil` – a scriptable fake THORNode/Midgard used by the end-to-end tests.
- `scripts/gen_aliases.py` – regenerates the THORChain ↔ 1Click asset id table.

## What is and isn't verified

Verified:

- The transaction encoder reproduces a real mainnet `MsgDeposit` byte for byte, and that
  transaction's signature verifies against this code's signing payload. A registration built by
  this code was accepted by a mainnet node's simulation up to the point of charging the fee.
- The amount/reference arithmetic matches THORNode's source and its `/thorchain/memo/check`
  endpoint, including 18-, 9- and 6-decimal assets.
- Status mapping is tested against unmodified mainnet responses for a completed memoless swap and
  a partially refunded streaming swap.
- Tokens and dry quotes (`EXACT_INPUT` and `EXACT_OUTPUT`) work against live mainnet.
- Successful swaps, refunds, wrong amounts, late deposits, expiry, restarts and upstream failures
  are covered end to end against a simulated THORChain.

Not verified:

- **No funded registration has been broadcast and no real swap has been run.** The first real
  run should be a small one on a cheap chain (LTC or DOGE).
- Byte-for-byte compatibility with a production 1Click client. The schemas follow 1Click's
  OpenAPI 0.1.10; a real client may depend on behaviour the spec does not describe.
- Behaviour during a vault rotation, and the explicit `r:<reference>` memo path.
- The relationship between THORChain's memo limit and the outbound fee is taken from reading the
  source: the service adds the outbound fee to the limit so that `minAmountOut` is what the
  recipient receives. If that reading is wrong, swaps refund slightly earlier than the stated
  slippage rather than later.

## License and attribution

Code: [MIT](LICENSE).

THORSwap API is powered by [THORChain](https://thorchain.org)
([GitHub](https://github.com/thorchain), [source](https://gitlab.com/thorchain/thornode)): every quote, swap and refund is
executed by the THORChain network through THORNode and Midgard. The THORChain name and logo
belong to their owners; the logo is taken from
[thorchain/Resources](https://github.com/thorchain/Resources) and is used here to show what the
project is built on. This is an independent project and is not operated or endorsed by the
THORChain or THORSwap teams.
