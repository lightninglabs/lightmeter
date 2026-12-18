// Package pricing turns the upstream provider's USD prices into the msat
// rate table quoted to L402 clients. The Table implements meterd.RateSource:
// meterd owns the metering mechanics, this package owns the economics.
package pricing

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/lightninglabs/aperture/meterd"
)

// ModelUSD holds the seller-side USD economics of a single model.
type ModelUSD struct {
	// InputUSDPerMTok is the upstream USD price per million input
	// tokens.
	InputUSDPerMTok float64

	// OutputUSDPerMTok is the upstream USD price per million output
	// tokens.
	OutputUSDPerMTok float64

	// CachedInputUSDPerMTok is the upstream USD price per million cached
	// input tokens; zero means no cache discount.
	CachedInputUSDPerMTok float64

	// BundleTokens overrides the table-wide bundle size for this model
	// when positive.
	BundleTokens int64

	// BundleSats, when positive, sizes the bundle at each refresh so that
	// it quotes this many satoshis, or at very high rates slightly more,
	// never less. It takes precedence over BundleTokens.
	BundleSats int64
}

// cachedPermille is the cached-input price in thousandths of the input
// price, rounded up so the discount never sells below the upstream ratio.
// Zero means no discount.
func cachedPermille(m *ModelUSD) int64 {
	if m.CachedInputUSDPerMTok <= 0 || m.InputUSDPerMTok <= 0 {
		return 0
	}
	p := int64(ceilIgnoringNoise(
		m.CachedInputUSDPerMTok / m.InputUSDPerMTok * 1000,
	))

	return min(max(p, 1), 1000)
}

// bundleTokensForSats sizes a bundle that meterd quotes at bundleSats,
// never less, given per-thousand-token rates. meterd prices a bundle at
// ceil(tokens * (in + out) / 2,000,000) sats. Below a blended rate of
// 2,000,000 msat per thousand tokens, the largest bundle at or under
// bundleSats quotes exactly bundleSats. Above it a token costs more than a
// sat, so that bundle can quote short (999 for 1,000), under Wavelength's
// 1,000-sat minimum; the result then takes one more token, which quotes
// above bundleSats by less than one token's price.
func bundleTokensForSats(bundleSats, inPerK, outPerK int64) int64 {
	rateSum := inPerK + outPerK
	if bundleSats <= 0 || rateSum <= 0 {
		return 0
	}
	tokens := new(big.Int).Mul(big.NewInt(bundleSats), big.NewInt(2_000_000))
	tokens.Quo(tokens, big.NewInt(rateSum))
	if !tokens.IsInt64() {
		return math.MaxInt64
	}
	n := max(tokens.Int64(), 1)

	if bundleQuote(n, inPerK, outPerK).Cmp(big.NewInt(bundleSats)) < 0 &&
		n < math.MaxInt64 {

		n++
	}

	return n
}

// bundleQuote is meterd's bundle price in sats, ceil(tokens * (in + out) /
// 2,000,000) for per-thousand-token rates, computed in big integers so a
// large bundle cannot overflow.
func bundleQuote(tokens, inPerK, outPerK int64) *big.Int {
	v := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(inPerK))
	v.Add(v, new(big.Int).Mul(big.NewInt(tokens), big.NewInt(outPerK)))
	v.Add(v, big.NewInt(1_999_999))

	return v.Quo(v, big.NewInt(2_000_000))
}

// TableConfig configures a Table.
type TableConfig struct {
	// MarginPercent is the markup applied on top of the upstream USD
	// price, in percent.
	MarginPercent float64

	// Models maps a model identifier to its USD pricing. These entries
	// are authoritative and survive upstream refreshes.
	Models map[string]*ModelUSD

	// DefaultUSD prices models discovered from the upstream model list
	// that have no explicit entry in Models. When nil, discovered
	// models without an entry are not sellable.
	DefaultUSD *ModelUSD

	// DefaultModel is the model used to price requests whose model is
	// missing or unknown.
	DefaultModel string

	// BundleTokens is the table-wide number of tokens sold per bundle.
	BundleTokens int64

	// BTCUSD supplies the BTC-USD rate. Required.
	BTCUSD BTCUSDSource

	// Lister supplies the upstream model list. Discovery is disabled
	// when nil, in which case only the configured Models are sellable.
	Lister ModelLister

	// RefreshInterval is how often the table refreshes the rate and the
	// model list. Refreshing is disabled when zero; the initial
	// snapshot then serves forever.
	RefreshInterval time.Duration

	// Logger receives refresh diagnostics. A default logger is used
	// when nil.
	Logger *slog.Logger
}

// modelEntry is one row of the computed rate table snapshot.
type modelEntry struct {
	rates        *meterd.ModelConfig
	bundleTokens int64
}

// Table is a refreshing rate table that satisfies meterd.RateSource. It
// converts the configured USD prices into msat-per-token rates at the
// current BTC-USD rate with the configured margin applied, and folds in the
// models discovered from the upstream provider.
type Table struct {
	cfg TableConfig
	log *slog.Logger

	mtx     sync.RWMutex
	entries map[string]*modelEntry

	quit chan struct{}
	wg   sync.WaitGroup
}

// A compile-time check that Table satisfies meterd.RateSource.
var _ meterd.RateSource = (*Table)(nil)

// NewTable builds a Table and computes its initial snapshot. The initial
// BTC-USD read must succeed, since a daemon with no rate table cannot quote
// anything.
func NewTable(ctx context.Context, cfg TableConfig) (*Table, error) {
	if cfg.BTCUSD == nil {
		return nil, fmt.Errorf("a BTC-USD source is required")
	}
	if cfg.BundleTokens <= 0 {
		return nil, fmt.Errorf("bundle tokens must be positive, "+
			"got %d", cfg.BundleTokens)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	t := &Table{
		cfg:  cfg,
		log:  logger,
		quit: make(chan struct{}),
	}

	if err := t.refresh(ctx); err != nil {
		return nil, fmt.Errorf("unable to compute the initial rate "+
			"table: %w", err)
	}
	t.logPrices()

	return t, nil
}

// logPrices logs every model's rates and bundle price from the current
// snapshot, so an operator can check what each model sells for.
func (t *Table) logPrices() {
	t.mtx.RLock()
	defer t.mtx.RUnlock()

	for _, name := range slices.Sorted(maps.Keys(t.entries)) {
		e := t.entries[name]
		in := e.rates.InputMsatPerThousandTokens
		out := e.rates.OutputMsatPerThousandTokens
		t.log.Info("Model priced", "model", name,
			"input_msat_per_ktok", in,
			"output_msat_per_ktok", out,
			"bundle_tokens", e.bundleTokens,
			"bundle_sats",
			bundleQuote(e.bundleTokens, in, out).Int64())
	}
}

// Start launches the periodic refresher when a refresh interval is
// configured.
func (t *Table) Start() {
	if t.cfg.RefreshInterval <= 0 {
		return
	}

	t.wg.Add(1)
	go t.refresher()
}

// Stop shuts the refresher down.
func (t *Table) Stop() {
	close(t.quit)
	t.wg.Wait()
}

// refresher periodically recomputes the rate table. A failed refresh keeps
// the previous snapshot, so a flaky upstream degrades to stale prices
// rather than an outage.
func (t *Table) refresher() {
	defer t.wg.Done()

	ticker := time.NewTicker(t.cfg.RefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(
				context.Background(), time.Minute,
			)
			if err := t.refresh(ctx); err != nil {
				t.log.Error("Rate table refresh failed, "+
					"keeping the previous snapshot",
					"err", err)
			}
			cancel()

		case <-t.quit:
			return
		}
	}
}

// maxMsatPrice is the ceiling accepted for the millisatoshi price of a
// full token bundle, mirroring meterd's own config guard. It protects the
// bundleTokens times per-token-rate arithmetic against int64 overflow.
const maxMsatPrice = int64(1) << 60

// refresh recomputes the full rate table snapshot: read the BTC-USD rate,
// list the upstream models when discovery is enabled, and convert every
// priced model into msat rates. A snapshot that fails validation (an
// unusable rate, an overflowing price) is rejected wholesale, keeping the
// previous snapshot in service.
func (t *Table) refresh(ctx context.Context) error {
	btcUSD, err := t.cfg.BTCUSD.Rate(ctx)
	if err != nil {
		return fmt.Errorf("unable to read the BTC-USD rate: %w", err)
	}

	// A NaN or infinite rate would slide through arithmetic comparisons
	// and reprice the catalog to the 1 msat floor, so it is rejected
	// here rather than trusted downstream.
	if math.IsNaN(btcUSD) || math.IsInf(btcUSD, 0) || btcUSD <= 0 {
		return fmt.Errorf("unusable BTC-USD rate %v", btcUSD)
	}

	// The configured models are authoritative. Discovered models fill
	// in around them at the default USD rates.
	usd := make(map[string]*ModelUSD, len(t.cfg.Models))
	for name, m := range t.cfg.Models {
		usd[name] = m
	}

	if t.cfg.Lister != nil {
		discovered, err := t.cfg.Lister.ListModels(ctx)
		switch {
		case err != nil:
			// Discovery failing is not fatal: the configured
			// models still price fine.
			t.log.Warn("Upstream model discovery failed",
				"err", err)

		case t.cfg.DefaultUSD == nil:
			// Without default USD rates there is nothing to
			// price discovered models at.

		default:
			for _, name := range discovered {
				if _, ok := usd[name]; !ok {
					usd[name] = t.cfg.DefaultUSD
				}
			}
		}
	}

	entries := make(map[string]*modelEntry, len(usd))
	for name, m := range usd {
		// Every model needs a price in both directions: a zero rate
		// would quote that direction as free.
		if !(m.InputUSDPerMTok > 0 && m.OutputUSDPerMTok > 0) {
			return fmt.Errorf("model %s: input and output USD "+
				"rates must both be positive", name)
		}

		bundleTokens := t.cfg.BundleTokens
		if m.BundleTokens > 0 {
			bundleTokens = m.BundleTokens
		}

		inMsat := MsatPerToken(
			m.InputUSDPerMTok, t.cfg.MarginPercent, btcUSD,
		)
		outMsat := MsatPerToken(
			m.OutputUSDPerMTok, t.cfg.MarginPercent, btcUSD,
		)

		// Exact rates in msat per thousand tokens: meterd prefers them
		// over the whole-msat per-token rates, so cheap models are no
		// longer rounded up to 1 msat per token.
		inPerK := MsatPerThousandTokens(
			m.InputUSDPerMTok, t.cfg.MarginPercent, btcUSD,
		)
		outPerK := MsatPerThousandTokens(
			m.OutputUSDPerMTok, t.cfg.MarginPercent, btcUSD,
		)
		if m.BundleSats > 0 {
			bundleTokens = bundleTokensForSats(
				m.BundleSats, inPerK, outPerK,
			)
		}

		// A positive USD price that converts to zero msat means the
		// conversion inputs were unusable (NaN, infinity, or a value
		// beyond the int64 range). Selling below cost is worse than
		// serving the previous snapshot, so the refresh fails.
		if (m.InputUSDPerMTok > 0 && inMsat == 0) ||
			(m.OutputUSDPerMTok > 0 && outMsat == 0) {

			return fmt.Errorf("model %s: unusable rate "+
				"conversion at BTC-USD %v", name, btcUSD)
		}

		// Guard the bundle quote arithmetic downstream in meterd
		// against int64 overflow, using the same ceiling its own
		// config validation applies.
		rateSum := inMsat + outMsat
		if rateSum < 0 ||
			(rateSum > 0 && bundleTokens > maxMsatPrice/rateSum) {

			return fmt.Errorf("model %s: bundle price "+
				"overflows: %d tokens at %d msat per token",
				name, bundleTokens, rateSum)
		}
		if bundleTokens <= 0 {
			return fmt.Errorf("model %s: bundle size resolves to "+
				"zero tokens", name)
		}

		entries[name] = &modelEntry{
			rates: &meterd.ModelConfig{
				InputMsatPerToken:           inMsat,
				OutputMsatPerToken:          outMsat,
				InputMsatPerThousandTokens:  inPerK,
				OutputMsatPerThousandTokens: outPerK,
				CachedInputPermille:         cachedPermille(m),
			},
			bundleTokens: bundleTokens,
		}
	}

	// Models that vanished from this refresh (delisted upstream, or a
	// transiently partial listing) carry their previous entry forward.
	// Clients hold paid bundles booked against those model names, and a
	// missing entry would strand their balances behind the model
	// mismatch guard. Config entries are unaffected: they are always in
	// the new snapshot.
	t.mtx.Lock()
	for name, entry := range t.entries {
		if _, ok := entries[name]; !ok {
			entries[name] = entry
			t.log.Warn("Model vanished from refresh, keeping "+
				"last-known rates", "model", name)
		}
	}
	t.entries = entries
	t.mtx.Unlock()

	t.log.Info("Rate table refreshed", "models", len(entries),
		"btc_usd", btcUSD)

	return nil
}

// ResolveModel maps a model identifier to a priced model and its current
// rates. Only a request naming no model falls back to the default model; a
// non-empty identifier absent from the table fails closed, per the
// meterd.RateSource contract: the server's model mismatch guard relies on
// unknown models failing resolution, otherwise an unpriced upstream model
// could ride a cheap bundle through the proxy. An unknown model, and a
// request naming no model when no default is configured, wrap
// meterd.ErrUnknownModel, so meterd answers them as the client's error
// (InvalidArgument, a 400 at the proxy). A configured default that is not
// in the table is the seller's error and stays an internal one.
func (t *Table) ResolveModel(model string) (string, *meterd.ModelConfig,
	error) {

	t.mtx.RLock()
	defer t.mtx.RUnlock()

	if model != "" {
		if entry, ok := t.entries[model]; ok {
			return model, entry.rates, nil
		}

		return "", nil, fmt.Errorf("%w: %q", meterd.ErrUnknownModel,
			model)
	}

	if t.cfg.DefaultModel == "" {
		return "", nil, fmt.Errorf("%w: no model named in the request "+
			"and no default model configured",
			meterd.ErrUnknownModel)
	}

	entry, ok := t.entries[t.cfg.DefaultModel]
	if !ok {
		// The operator's default is missing from the table, which is
		// the seller's error, not the client's, so it stays internal.
		return "", nil, fmt.Errorf("default model %q is not priced",
			t.cfg.DefaultModel)
	}

	return t.cfg.DefaultModel, entry.rates, nil
}

// BundleTokens returns the bundle size sold for the given model, falling
// back to the table-wide size for unknown models.
func (t *Table) BundleTokens(model string) int64 {
	t.mtx.RLock()
	defer t.mtx.RUnlock()

	if entry, ok := t.entries[model]; ok {
		return entry.bundleTokens
	}

	return t.cfg.BundleTokens
}

// MsatPerThousandTokens converts an upstream USD-per-million-token price
// into an exact millisatoshi price per thousand tokens, with the margin
// applied, rounded up (at least 1 for any positive price). meterd prefers
// these rates, so models cheaper than 1 msat per token keep their real price:
//
//	msat/ktok = usdPerMTok * 1e8 * (1 + margin/100) / btcUSD.
//
// Unusable inputs and out-of-range results return 0, as for MsatPerToken.
func MsatPerThousandTokens(usdPerMTok, marginPercent, btcUSD float64) int64 {
	if math.IsNaN(usdPerMTok) || math.IsInf(usdPerMTok, 0) ||
		math.IsNaN(marginPercent) || math.IsInf(marginPercent, 0) ||
		math.IsNaN(btcUSD) || math.IsInf(btcUSD, 0) {

		return 0
	}
	if usdPerMTok <= 0 || btcUSD <= 0 {
		return 0
	}

	// usd per million tokens -> msat per thousand tokens:
	// usd/1e6 per token * 1e11/btcUSD msat per usd * 1000 tokens.
	msat := usdPerMTok * 100_000_000 * (1 + marginPercent/100) / btcUSD
	if math.IsNaN(msat) || msat >= float64(math.MaxInt64) || msat < 0 {
		return 0
	}

	return max(int64(ceilIgnoringNoise(msat)), 1)
}

// ceilIgnoringNoise rounds up, but first drops floating-point noise below
// a billionth of a unit. Without it an exact price such as 2,750 msat
// computes as 2,750.0000000000005 and rounds up to 2,751, overcharging by a
// whole unit. A real fraction of that size is not a price anyone can pay.
func ceilIgnoringNoise(x float64) float64 {
	return math.Ceil(x - 1e-9)
}

// MsatPerToken converts an upstream USD-per-million-token price into a
// millisatoshi-per-token rate at the given BTC-USD rate, with the margin
// applied. The result rounds up, and any positive USD price yields at least
// one msat so a real cost never converts to free:
//
//	msat = usdPerMTok / 1e6 [USD/tok] / btcUSD [BTC/USD] * 1e8 [sat/BTC]
//	       * 1e3 [msat/sat] * (1 + margin/100)
//	     = usdPerMTok * 1e5 * (1 + margin/100) / btcUSD.
//
// Unusable inputs (NaN, infinities, non-positive values) and results
// beyond the int64 range all return 0, which callers must treat as "no
// price" rather than "free": converting int64(math.Ceil(x)) of an
// out-of-range float is platform-defined and could otherwise wrap an
// absurdly high price into a near-free one.
func MsatPerToken(usdPerMTok, marginPercent, btcUSD float64) int64 {
	if math.IsNaN(usdPerMTok) || math.IsInf(usdPerMTok, 0) ||
		math.IsNaN(marginPercent) || math.IsInf(marginPercent, 0) ||
		math.IsNaN(btcUSD) || math.IsInf(btcUSD, 0) {

		return 0
	}

	if usdPerMTok <= 0 || btcUSD <= 0 {
		return 0
	}

	msat := usdPerMTok * 100_000 * (1 + marginPercent/100) / btcUSD

	if math.IsNaN(msat) || msat >= float64(math.MaxInt64) || msat < 0 {
		return 0
	}

	n := int64(math.Ceil(msat))
	if n < 1 {
		n = 1
	}

	return n
}
