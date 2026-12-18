package lightmeter

import (
	"testing"
	"time"

	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/lightmeter/store"
	"github.com/stretchr/testify/require"
)

// validConfig returns a config that passes validation, for the negative
// cases to perturb.
func validConfig() *Config {
	cfg := NewConfig()
	cfg.DBPath = "/tmp/test.db"
	cfg.Models = map[string]*ModelPricing{
		"glm": {InputUSDPerMTok: 0.55, OutputUSDPerMTok: 2.15},
	}
	cfg.DefaultModel = "glm"

	return cfg
}

// TestValidateBaseline checks that the reference config is accepted.
func TestValidateBaseline(t *testing.T) {
	require.NoError(t, validConfig().validate())
}

// TestValidateReservationTTL checks that the reservation TTL defaults to 30
// minutes and that a value below a minute is refused.
func TestValidateReservationTTL(t *testing.T) {
	cfg := validConfig()
	require.Equal(t, 30*time.Minute, cfg.ReservationTTL)

	cfg.ReservationTTL = time.Minute
	require.NoError(t, cfg.validate())

	for _, ttl := range []time.Duration{
		0, -time.Minute, 30 * time.Nanosecond, 59 * time.Second,
	} {
		cfg.ReservationTTL = ttl
		require.ErrorContains(t, cfg.validate(), "reservationttl")
	}
}

// TestStoreConfig checks that the daemon hands its settings on to the store.
func TestStoreConfig(t *testing.T) {
	cfg := validConfig()
	cfg.ReservationTTL = 45 * time.Minute
	cfg.RetentionDays = 7
	cfg.MaxUnauthorizedBundles = 12
	cfg.UnauthorizedBundleTTL = 2 * time.Hour

	require.Equal(t, store.StoreConfig{
		Path:            cfg.DBPath,
		MaxUnauthorized: 12,
		MinEvictionAge:  2 * time.Hour,
		Retention:       7 * 24 * time.Hour,
		ReservationTTL:  45 * time.Minute,
	}, storeConfig(cfg))

	// Without a TTL for unauthorized bundles the eviction age falls back
	// to meterd's default.
	cfg.UnauthorizedBundleTTL = 0
	require.Equal(
		t, meterd.DefaultUnauthorizedBundleTTL,
		storeConfig(cfg).MinEvictionAge,
	)
}

// TestValidatePlaintextNonLoopback checks that a plaintext gRPC listener
// is refused off loopback: the metering calls move balances.
func TestValidatePlaintextNonLoopback(t *testing.T) {
	cfg := validConfig()
	cfg.ListenAddr = "0.0.0.0:10020"
	require.Error(t, cfg.validate())

	// An empty host binds every interface too.
	cfg.ListenAddr = ":10020"
	require.Error(t, cfg.validate())

	// Loopback binds stay fine in plaintext.
	for _, addr := range []string{
		"127.0.0.1:10020", "localhost:10020", "[::1]:10020",
	} {
		cfg = validConfig()
		cfg.ListenAddr = addr
		require.NoError(t, cfg.validate(), addr)
	}
}

// TestValidateNonLoopbackRequiresClientAuth checks that server-only TLS is
// not enough off loopback: it encrypts the link but accepts any caller, so
// a client CA (mutual TLS) is required.
func TestValidateNonLoopbackRequiresClientAuth(t *testing.T) {
	cfg := validConfig()
	cfg.ListenAddr = "10.0.0.5:10020"
	cfg.TLSCertPath = "/tls.cert"
	cfg.TLSKeyPath = "/tls.key"
	require.ErrorContains(t, cfg.validate(), "tlsclientcapath")

	// A client CA makes the same bind acceptable.
	cfg.TLSClientCAPath = "/client-ca.pem"
	require.NoError(t, cfg.validate())

	// Server-only TLS stays fine on loopback.
	cfg = validConfig()
	cfg.TLSCertPath = "/tls.cert"
	cfg.TLSKeyPath = "/tls.key"
	require.NoError(t, cfg.validate())

	// A client CA without a server certificate cannot work.
	cfg = validConfig()
	cfg.TLSClientCAPath = "/client-ca.pem"
	require.ErrorContains(t, cfg.validate(), "requires tlscertpath")
}

// TestValidateWebhookPath checks that an enabled webhook listener needs a
// well-formed mount path and a secret.
func TestValidateWebhookPath(t *testing.T) {
	cfg := validConfig()
	cfg.Webhook.ListenAddr = "127.0.0.1:10021"
	cfg.Webhook.Secret = "s"
	cfg.Webhook.Path = "no-slash"
	require.Error(t, cfg.validate())

	cfg.Webhook.Path = "/hooks"
	require.NoError(t, cfg.validate())

	cfg.Webhook.Secret = ""
	require.Error(t, cfg.validate())
}

// TestValidateRateSanity checks the pricing input bounds.
func TestValidateRateSanity(t *testing.T) {
	cfg := validConfig()
	cfg.Pricing.MarginPercent = -1
	require.Error(t, cfg.validate())

	cfg = validConfig()
	cfg.Models["glm"].InputUSDPerMTok = maxUSDPerMTok * 2
	require.Error(t, cfg.validate())

	cfg = validConfig()
	cfg.RefreshInterval = 1
	require.Error(t, cfg.validate())
}

// TestValidateDiscoveryDefaultModel checks that the default model may be
// priced through discovery defaults rather than the models map.
func TestValidateDiscoveryDefaultModel(t *testing.T) {
	cfg := NewConfig()
	cfg.DBPath = "/tmp/test.db"
	cfg.DefaultModel = "discovered/model"
	cfg.Pricing.DefaultUSD = &ModelPricing{
		InputUSDPerMTok:  0.5,
		OutputUSDPerMTok: 1.5,
	}
	require.NoError(t, cfg.validate())

	// Without discovery defaults, an unknown default model is still an
	// error.
	cfg.Pricing.DefaultUSD = nil
	require.Error(t, cfg.validate())
}

// TestValidateCachedPriceNeedsInput checks that a cached-input price is
// rejected when there is no input price to discount, instead of being
// accepted and doing nothing.
func TestValidateCachedPriceNeedsInput(t *testing.T) {
	cfg := validConfig()
	cfg.Models["glm"].InputUSDPerMTok = 0
	cfg.Models["glm"].CachedInputUSDPerMTok = 0.5
	require.ErrorContains(t, cfg.validate(), "cachedinputusdpermtok")
}

// TestValidateBundleSats checks the sats-priced bundle rules: it needs a
// rate to size from, and it cannot be combined with a token size.
func TestValidateBundleSats(t *testing.T) {
	cfg := validConfig()
	cfg.Models["glm"].BundleSats = 1000
	cfg.Models["glm"].InputUSDPerMTok = 0
	cfg.Models["glm"].OutputUSDPerMTok = 0
	require.ErrorContains(t, cfg.validate(), "positive input or output")

	cfg = validConfig()
	cfg.Models["glm"].BundleSats = 1000
	cfg.Models["glm"].BundleTokens = 500_000
	require.ErrorContains(t, cfg.validate(), "exclusive")

	cfg = validConfig()
	cfg.Models["glm"].BundleSats = 1000
	require.NoError(t, cfg.validate())
}

// TestValidateDefaultUSDNoPerModelOverrides checks that discovery defaults
// cannot carry a fixed bundle price or a cache discount, since those would
// apply to every discovered model.
func TestValidateDefaultUSDNoPerModelOverrides(t *testing.T) {
	cfg := validConfig()
	cfg.Pricing.DefaultUSD = &ModelPricing{
		InputUSDPerMTok:  1,
		OutputUSDPerMTok: 2,
		BundleSats:       1000,
	}
	require.ErrorContains(t, cfg.validate(), "bundlesats")

	cfg.Pricing.DefaultUSD = &ModelPricing{
		InputUSDPerMTok:       1,
		OutputUSDPerMTok:      2,
		CachedInputUSDPerMTok: 0.1,
	}
	require.ErrorContains(t, cfg.validate(), "cachedinputusdpermtok")
}

// TestModelUSDCopiesEveryPrice checks that every configured price reaches
// the pricing table.
func TestModelUSDCopiesEveryPrice(t *testing.T) {
	m := &ModelPricing{
		InputUSDPerMTok:       0.13,
		OutputUSDPerMTok:      0.26,
		CachedInputUSDPerMTok: 0.028,
		BundleTokens:          5,
		BundleSats:            1000,
	}
	got := modelUSD(m)
	require.Equal(t, m.InputUSDPerMTok, got.InputUSDPerMTok)
	require.Equal(t, m.OutputUSDPerMTok, got.OutputUSDPerMTok)
	require.Equal(t, m.CachedInputUSDPerMTok, got.CachedInputUSDPerMTok)
	require.Equal(t, m.BundleTokens, got.BundleTokens)
	require.Equal(t, m.BundleSats, got.BundleSats)
}
