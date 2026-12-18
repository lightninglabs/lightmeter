package lightmeter

import (
	"os"
	"path/filepath"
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
// is refused off loopback: the metering calls are unauthenticated and
// move money.
func TestValidatePlaintextNonLoopback(t *testing.T) {
	cfg := validConfig()
	cfg.ListenAddr = "0.0.0.0:10020"
	require.Error(t, cfg.validate())

	// TLS makes the same bind acceptable.
	cfg.TLSCertPath = "/tls.cert"
	cfg.TLSKeyPath = "/tls.key"
	require.NoError(t, cfg.validate())

	// Loopback binds stay fine in plaintext.
	cfg = validConfig()
	cfg.ListenAddr = "localhost:10020"
	require.NoError(t, cfg.validate())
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

// TestValidateCachedPriceBounds checks that a cached-input price may not
// exceed the input price it discounts.
func TestValidateCachedPriceBounds(t *testing.T) {
	cfg := validConfig()
	cfg.Models["glm"].CachedInputUSDPerMTok = 0.56
	require.ErrorContains(t, cfg.validate(), "cachedinputusdpermtok")

	cfg.Models["glm"].CachedInputUSDPerMTok = 0.55
	require.NoError(t, cfg.validate())
}

// TestValidateModelNeedsBothRates checks that every model, configured or
// discovered through pricing.defaultusd, needs a positive input and output
// rate. A missing key decodes as zero, so an empty entry is refused too.
func TestValidateModelNeedsBothRates(t *testing.T) {
	cases := []struct {
		name    string
		in, out float64
	}{
		{name: "empty", in: 0, out: 0},
		{name: "no input", in: 0, out: 2.15},
		{name: "no output", in: 0.55, out: 0},
		{name: "negative input", in: -0.55, out: 2.15},
		{name: "negative output", in: 0.55, out: -2.15},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := &ModelPricing{
				InputUSDPerMTok:  c.in,
				OutputUSDPerMTok: c.out,
			}

			cfg := validConfig()
			cfg.Models["glm"] = m
			require.ErrorContains(t, cfg.validate(), "positive")

			// A sats-priced bundle needs both rates as well.
			cfg.Models["glm"].BundleSats = 1000
			require.ErrorContains(t, cfg.validate(), "positive")

			cfg = validConfig()
			cfg.Pricing.DefaultUSD = &ModelPricing{
				InputUSDPerMTok:  c.in,
				OutputUSDPerMTok: c.out,
			}
			require.ErrorContains(t, cfg.validate(), "positive")
		})
	}
}

// TestLoadConfigEmptyModel checks that a model entry or a defaultusd block
// that sets no rates is refused when the file loads.
func TestLoadConfigEmptyModel(t *testing.T) {
	for _, body := range []string{
		baseYAML + `  "free": {}` + "\n",
		baseYAML + "pricing:\n  defaultusd: {}\n",
	} {
		path := writeConfig(t, body)
		_, err := LoadConfig([]string{"--config", path})
		require.ErrorContains(t, err, "must both be set and positive")
	}
}

// TestValidateBundleSats checks the sats-priced bundle rules: it cannot be
// combined with a token size.
func TestValidateBundleSats(t *testing.T) {
	cfg := validConfig()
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

// writeConfig writes body to a config file in a temporary directory and
// returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "lightmeter.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

	return path
}

// baseYAML is a minimal config file that loads, for the decoding cases to
// extend.
const baseYAML = `
dbpath: "/tmp/test.db"
defaultmodel: "glm"
models:
  "glm":
    inputusdpermtok: 0.55
    outputusdpermtok: 2.15
`

// TestLoadConfigUnknownKey checks that a key the config does not know is
// refused at every level, instead of being dropped and leaving the
// setting at its default.
func TestLoadConfigUnknownKey(t *testing.T) {
	// The base file loads, so each failure below is the misspelt key.
	_, err := LoadConfig([]string{"--config", writeConfig(t, baseYAML)})
	require.NoError(t, err)

	cases := []struct {
		name string
		body string
		key  string
	}{{
		name: "top level",
		body: baseYAML + "bundletoken: 500000\n",
		key:  "bundletoken",
	}, {
		name: "model entry",
		body: baseYAML + "    inputusdpermtoken: 1\n",
		key:  "inputusdpermtoken",
	}, {
		name: "pricing",
		body: baseYAML + "pricing:\n  margin: 25\n",
		key:  "margin",
	}, {
		name: "pricing defaultusd",
		body: baseYAML + "pricing:\n  defaultusd:\n" +
			"    inputusdpermtok: 1\n" +
			"    outputusdpermtok: 2\n" +
			"    outputusdpermtoken: 3\n",
		key: "outputusdpermtoken",
	}, {
		name: "number as a key",
		body: baseYAML + "pricing:\n  marginpercent: 25\n  1: x\n",
		key:  "1 at line",
	}, {
		name: "bool as a key",
		body: baseYAML + "webhook:\n  true: x\n",
		key:  "true at line",
	}, {
		name: "null as a key",
		body: baseYAML + "~: x\n",
		key:  "null at line",
	}, {
		name: "second document",
		body: baseYAML + "---\nbundletoken: 1\n",
		key:  "2 YAML documents",
	}, {
		name: "pricing btcusd",
		body: baseYAML + "pricing:\n  btcusd:\n    static: 1\n",
		key:  "static",
	}, {
		name: "webhook",
		body: baseYAML + "webhook:\n  secrets: s\n",
		key:  "secrets",
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := writeConfig(t, c.body)
			_, err := LoadConfig([]string{"--config", path})
			require.ErrorContains(t, err, c.key)
		})
	}
}

// TestLoadConfigSample checks that the shipped sample config loads, and
// that command line flags still override it.
func TestLoadConfigSample(t *testing.T) {
	cfg, err := LoadConfig([]string{
		"--config", "lightmeter.sample.yaml",
		"--dbpath", "/tmp/override.db",
	})
	require.NoError(t, err)
	require.Equal(t, "/tmp/override.db", cfg.DBPath)
	require.Equal(t, 25.0, cfg.Pricing.MarginPercent)
	require.Contains(t, cfg.Models, "zai-org/GLM-4.7")
}

// TestLoadConfigMergeKey checks that a YAML merge key still loads: the key
// check lets it through, and strict decoding must too. The YAML library
// refuses a key that repeats one the merge brought in, so the merged entry
// only adds a key.
func TestLoadConfigMergeKey(t *testing.T) {
	body := `
dbpath: "/tmp/test.db"
defaultmodel: "glm"
models:
  "glm": &glm
    inputusdpermtok: 0.55
    outputusdpermtok: 2.15
  "glm-big":
    <<: *glm
    bundletokens: 2000000
`
	cfg, err := LoadConfig([]string{"--config", writeConfig(t, body)})
	require.NoError(t, err)
	require.Equal(t, 0.55, cfg.Models["glm-big"].InputUSDPerMTok)
	require.Equal(t, 2.15, cfg.Models["glm-big"].OutputUSDPerMTok)
	require.EqualValues(t, 2_000_000, cfg.Models["glm-big"].BundleTokens)
}
