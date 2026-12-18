# Operations: running lightmeter behind an aperture

This document covers deployment: wiring the two daemons together, the
database, reconciliation against Baseten's billing, and the failure modes
worth alarming on.

## Minimal deployment

Two processes and one config file each.

**lightmeter** (`lightmeter.yaml`, full reference in
[`lightmeter.sample.yaml`](../lightmeter.sample.yaml)):

```yaml
listenaddr: "127.0.0.1:10020"
dbpath: "/var/lib/lightmeter/lightmeter.db"
defaultmodel: "zai-org/GLM-4.7"
bundletokens: 1000000

models:
  "zai-org/GLM-4.7":
    inputusdpermtok: 0.55
    outputusdpermtok: 2.15

pricing:
  marginpercent: 25
```

**aperture**, pointing its inference service at lightmeter and at Baseten:

```yaml
services:
  - name: "inference"
    hostregexp: '^.*$'
    pathregexp: '^/v1/.*$'
    address: "inference.baseten.co:443"
    protocol: https
    headers:
      Authorization: "Bearer <baseten-api-key>"
    dynamicprice:
      enabled: true
      grpcaddress: "127.0.0.1:10020"
      insecure: true
      metered: true
```

`metered: true` is the switch that makes aperture consult the price server
on every authenticated request and stream usage reports back; without it,
lightmeter only ever sees GetPrice. The Baseten API key lives in aperture's
service headers; lightmeter needs a key only when model discovery is
enabled (`baseten.apikeypath`).

Keep the gRPC listener on loopback, next to aperture. Its calls book
bundles and move balances, and it has no application-level authentication.
Server-only TLS (`tlscertpath`/`tlskeypath`) encrypts the link but does not
identify the caller, so it is only accepted on loopback. The daemon refuses
to start with a `listenaddr` that is not loopback unless mutual TLS is
configured: `tlscertpath`, `tlskeypath` and `tlsclientcapath`. Every caller
must then present a client certificate issued by that CA. The webhook
listener, when enabled, is the only piece that should ever face the
internet.

### Running aperture on another host

aperture's `dynamicprice` client can check the server certificate
(`tlscertpath`) but cannot present a client certificate, so it cannot talk
to a mutual TLS listener directly. Until it can, use one of these:

- **Co-locate** (recommended): run lightmeter on the aperture host, bound
  to `127.0.0.1`, with `insecure: true` on the aperture side.
- **Tunnel**: keep lightmeter on its own loopback and reach it over an
  authenticated tunnel (SSH port forward, WireGuard) that ends on the
  lightmeter host.
- **mTLS sidecar**: bind lightmeter with mutual TLS, and run a TLS client
  proxy on the aperture host (ghostunnel, stunnel, envoy) that listens on
  aperture's loopback and presents the client certificate. aperture points
  `grpcaddress` at the sidecar with `insecure: true`. Like a co-located
  lightmeter, the sidecar's port is open to every process on that host.

```yaml
# lightmeter.yaml, mutual TLS off loopback
listenaddr: "10.0.0.5:10020"
tlscertpath: "/etc/lightmeter/tls.cert"
tlskeypath: "/etc/lightmeter/tls.key"
tlsclientcapath: "/etc/lightmeter/client-ca.pem"
```

Issue the client certificate from a CA kept for this link only, not a
public CA: every certificate that chains to `tlsclientcapath` is accepted
as aperture. The client certificate needs the `clientAuth` extended key
usage, and the client must send any intermediate certificates with it.

For the buyer side of a full regtest rehearsal (funded wallet, Pi with the
pi-402 extension, this stack fronting a fake model), see pi-402's
[`dev/regtest/`](https://github.com/lightninglabs/pi-402/tree/main/dev/regtest)
harness, which was used to validate this exact topology end to end.

## The database

One sqlite file (WAL mode, single writer) with three tables:

- `bundles`: the live balances, keyed by L402 token ID. What
  AuthorizeRequest reads and ReportUsage debits.
- `usage_events`: append-only ledger, one row per debit (token, model,
  tokens, timestamp). This is the seller's sales record.
- `provider_events`: billing events ingested from webhooks, raw payload
  included.

Backing up the file (or WAL-checkpointing then copying) preserves all
seller state. Deleting it forgets outstanding bundles, which means paid
clients lose their balances: treat it like the money database it is.

In-flight reservations are deliberately *not* persisted. They bound
concurrent overdraw within a running process; on restart there are no
in-flight requests, so an empty reservation table is the correct state.

A reservation whose usage report never arrives is dropped after
`reservationttl` (30 minutes by default). Set it above the longest request
the upstream serves: a request still running when its reservation expires no
longer holds its share of the bundle, and another request can be admitted
against it. The cost of a longer value is that a reservation whose report was
lost, after a proxy crash for example, holds its share for that long, and a
request that does not fit beside it is told to retry later. The default was
10 minutes before this option existed.

## Reconciliation

Metering happens at the proxy edge, billing happens at Baseten, and the two
can drift: a crashed stream that never produced a usage object, a
compressed tail that could not be parsed, a bug. Reconciliation makes the
drift visible instead of silent.

Enable the webhook listener:

```yaml
webhook:
  listenaddr: "127.0.0.1:10021"
  secret: "<shared-hmac-secret>"
  path: "/webhooks/baseten"
  recontoken: "<admin-bearer-token>"
```

Point Baseten's billing webhooks at it (through your TLS-terminating
ingress). Payloads are verified with HMAC-SHA256 over the raw body
(`X-Baseten-Signature`, `v1=<hex>` or bare hex), stored verbatim, and
parsed tolerantly for model and token counts. Every event dedupes on
redelivery: events carrying an upstream ID dedupe on it, and events
without one get a content-hash ID, so a captured payload cannot be
replayed into extra ledger rows.

Then compare the books. The report requires the `recontoken` bearer token
(and is disabled entirely when no token is configured), since token
volumes are revenue-shaped data on a listener that may face the internet:

```
$ curl -s -H 'Authorization: Bearer <admin-bearer-token>' \
    'localhost:10021/recon?since=2026-07-01T00:00:00Z' | jq
{
  "since": "2026-07-01T00:00:00Z",
  "models": {
    "zai-org/GLM-4.7": {
      "metered_tokens": 1482930,
      "provider_tokens": 1490112,
      "delta_tokens": -7182
    }
  }
}
```

`delta_tokens` is metered minus provider-billed. A small steady negative
delta is expected (responses that failed mid-stream still cost Baseten
tokens but produced no usage object). A *growing* negative delta is the
alarm condition: the provider is billing usage the meter never charged
for, i.e. the seller is leaking money. Alert on its slope, not its value.

Cached-input pricing shifts the expected delta. Recon compares weighted
ledger tokens (a cached prompt token counts at its discounted value) with
the provider's raw counts, so a fully billed request with a cache hit shows
a negative delta by design. The alarm is still the slope of the unexplained
part: a growing gap that the cache hits do not account for.

## Upgrading to per-thousand-token rates

This version prices with rates in msat per thousand tokens and admits a
request only when its estimate fits. An existing config keeps working, but:

- **Cheap models quote less.** They are no longer rounded up to 1 msat per
  token. A one million token DeepSeek V4 Flash bundle drops from 1,000 to 358
  sats, which is under the mainnet Wavelength operator's 1,000-sat receive
  minimum. Set `bundlesats` on such a model to keep the price at a minimum.
- **The proxy needs aperture 7d534da or later.** When other requests hold
  reservations and a new request's estimate does not fit what is left, it is
  refused with "retry later". An older aperture answers that with a fresh
  402, so the buyer pays for another bundle.
- **A stream without usage settles at its estimate.** A response that ends
  with output but no usage object debits the reserved estimate.

## Failure modes

| Failure | Behavior | Operator action |
|---|---|---|
| Coinbase spot unreachable at startup | Daemon refuses to start (no rate table, nothing can be priced). | Fix connectivity, or pin `pricing.btcusd.staticrate`. |
| Coinbase spot fails after startup | Previous snapshot keeps serving; refresh retries on the interval. | Alarm on repeated refresh failures: stale prices during a BTC move are bounded but real exposure. |
| Baseten `/v1/models` fails | Discovery skipped; configured models keep pricing. | None required. |
| lightmeter down entirely | Aperture's metered path fails closed: no authorization means no request reaches Baseten. Denied requests, not free ones. | Restart; balances are in sqlite, buyers resume on their existing credentials. |
| Webhook secret mismatch | Events rejected with 401, logged. | Rotate the shared secret on both ends. |
| Response tail unparseable (no usage object in a complete 200) | Nothing debited; loud warning logged (this is the money-leak case the recon report catches). | Investigate the model's response shape; check for a non-identity Content-Encoding upstream. |

The general stance: pricing degrades gracefully (stale beats dead), but
authorization fails closed (unpriced beats free).
