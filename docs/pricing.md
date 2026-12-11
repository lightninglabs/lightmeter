# Pricing: from Baseten's USD sticker to msat per token

Everything the daemon quotes derives from one pipeline: an upstream USD
price per million tokens, a margin, and a BTC-USD rate. This document
follows a price through that pipeline and explains the policy knobs around
it.

## The conversion

Baseten publishes model prices in USD per million tokens, split by
direction (input/prompt vs output/completion). Lightning amounts are
millisatoshis. The bridge, `pricing.MsatPerThousandTokens`:

```
msat_per_ktok = usd_per_mtok * 1e8 * (1 + margin/100) / btc_usd
```

Per thousand tokens, so a price below 1 msat per token keeps its real value,
which meterd prefers. The per-token rate
`pricing.MsatPerToken` remains only for the sanity check that a positive USD
price converts to a positive amount.

A worked example: output at $2.15 per MTok, 25% margin, BTC at $100,000:

```
2.15 * 1e8 * 1.25 / 100000 = 2687.5  →  2,688 msat per thousand tokens
```

Three rounding rules protect the seller:

- The result **rounds up** (`math.Ceil`), never down.
- Any positive USD price floors at **1 msat per thousand tokens**. A cost
  never converts to free, no matter how strong bitcoin gets.
- Floating-point noise below a billionth of a unit is dropped before the
  rounding, so an exact price stays exact: 2,750 msat is not 2,751.

These per-thousand-token msat rates are exactly what the embedded meterd core
prices with: a bundle quote is `ceil(bundleTokens * (input + output) / 2,000,000)`
sats (the blended rate), and usage reports debit bundle tokens weighted by
direction when the response's usage object splits them, so the msat value
drawn down always matches the msat value served.

## Where each input comes from

**USD prices.** The `models` map in the config is authoritative: each entry
has `inputusdpermtok` and `outputusdpermtok` (copy them from Baseten's
price list). Both are required and must be positive, here and in
`pricing.defaultusd`; the daemon refuses to start otherwise. Entries
survive refreshes and are never overridden by discovery.

**Discovered models.** With a Baseten API key configured, the table
periodically fetches `/v1/models` and adds any model missing from the
config at the `pricing.defaultusd` rates. Set conservative defaults: they
are the price of being surprised by a new model. Omit `defaultusd` to make
discovery additive-only in catalog terms but unsellable in practice, i.e.
only explicitly priced models resolve.

**BTC-USD.** Two sources:

- `pricing.btcusd.staticrate` pins the rate. Use for regtest and tests.
- Otherwise the daemon polls Coinbase's public spot endpoint
  (`/v2/prices/BTC-USD/spot`) on the refresh interval.

**Margin.** `pricing.marginpercent` applies to every model uniformly, on
top of the upstream USD price. 25 means clients pay 1.25 times what Baseten
charges the seller.

The margin is pure margin: bundles are *priced* at the blended
(input+output)/2 rate, and usage reports *debit* by direction, charging a
completion token as `outRate/blend` bundle tokens (rounding up). The msat
value drawn from a bundle therefore always matches the msat value served,
whatever prompt/completion mix the buyer chooses, so the margin never has
to double as insurance against an output-heavy workload.

## Refresh semantics

The table recomputes as one atomic snapshot every `refreshinterval`
(15 minutes by default): read the BTC-USD rate, list the models, convert
everything, swap the map under a lock. Requests always price against a
complete, consistent snapshot.

Failure is asymmetric by design:

- The **initial** snapshot must succeed or the daemon refuses to start. A
  price server with no prices would fail every request anyway; better to
  fail loudly at startup.
- A **later** failed refresh logs and keeps the previous snapshot. A flaky
  Coinbase or Baseten degrades to slightly stale prices, not an outage.
  Watch the logs for repeated refresh failures: stale prices during a
  sharp BTC move are a real (bounded) exposure.

Model *removal* is deliberately conservative: a model that disappears from
`/v1/models` keeps its last-known entry (and a config entry always
survives), so outstanding paid bundles booked against it keep resolving.
Requests naming a model the table has *never* priced fail closed: they are
neither quoted nor served, since an unpriced model riding another model's
bundle is exactly the arbitrage the mismatch guard exists to stop. Only a
request naming no model at all falls back to `defaultmodel`.

## Bundle policy

One L402 payment buys one bundle. Size is policy:

- `bundletokens` sets the daemon-wide bundle size (default one million
  tokens).
- A per-model `bundletokens` override tunes the purchase size to the
  model's price, so a premium model can sell in smaller increments. A
  bundle should cost enough sats that one Lightning payment amortizes
  well, but little enough that a client's unspent balance stays an
  acceptable float.

- A per-model `bundlesats` fixes the bundle's price instead of its size.
  Each refresh sizes the bundle so it quotes that many sats. At very high
  rates (above 2,000,000 msat per thousand tokens) one token costs more than
  a sat, and the quote can be above `bundlesats` by less than one token's
  price; it is never below it. Use it when the receiving wallet has a
  minimum invoice amount. It cannot be set with `bundletokens`, or on
  `defaultusd`.
- A per-model `cachedinputusdpermtok` bills prompt tokens served from the
  upstream cache at that price instead of the input price. meterd gets it as
  a permille of the input price, rounded up. It cannot be above the input
  price, or set on `defaultusd`.

The trade is prepayment float against payment frequency. At 1M tokens at
the README's example prices, a bundle quotes 1,750 sats; a
buyer burning 1,000 tokens per request pays about once per thousand
requests.

## What the client sees

None of this machinery is visible to the buyer. The 402 challenge carries a
plain satoshi invoice; the buyer's budget policy (pi-402 asserts per-request
and daily ceilings on the quoted total outflow) decides whether to pay it.
Per-token prices, margin, and the BTC-USD rate stay server-side, which is
what lets the seller adjust them without a protocol change.
