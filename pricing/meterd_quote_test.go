package pricing

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/pricesrpc"
)

// TestBundleQuoteThroughMeterd prices a sats-sized bundle through meterd's
// own GetPrice, not a copy of its formula. At these rates the blended rate
// is above 2,000,000 msat per thousand tokens, where the largest bundle
// under the target quoted 999 sats for a 1,000-sat target.
func TestBundleQuoteThroughMeterd(t *testing.T) {
	const target = 1000

	cfg := TableConfig{
		Models: map[string]*ModelUSD{
			"big": {
				InputUSDPerMTok:  1500,
				OutputUSDPerMTok: 1500,
				BundleSats:       target,
			},
		},
		DefaultModel: "big",
		BundleTokens: 1_000_000,
		BTCUSD:       StaticBTCUSD(100_000),
	}
	table, err := NewTable(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	srv, err := meterd.NewServer(&meterd.Config{
		StatePath: t.TempDir() + "/state.json",
	}, meterd.WithRateSource(table))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	req := "POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: seller.test\r\n" +
		"Content-Type: application/json\r\n\r\n" +
		`{"model":"big","messages":[]}`
	resp, err := srv.GetPrice(context.Background(), &pricesrpc.GetPriceRequest{
		HttpRequestText: req,
		Path:            "/v1/chat/completions",
	})
	if err != nil {
		t.Fatalf("GetPrice: %v", err)
	}

	// Never below the target: Wavelength refuses sends under 1,000 sats.
	// Above it by at most one sat, the step of a single token.
	if resp.PriceSats < target || resp.PriceSats > target+1 {
		t.Fatalf("quote %d sats for a %d-sat bundle", resp.PriceSats,
			target)
	}
}

// TestStartupLogsBundlePrice checks that the table logs each model's bundle
// price when it starts, and that the logged price is what meterd's own
// GetPrice quotes for that model.
func TestStartupLogsBundlePrice(t *testing.T) {
	var buf bytes.Buffer
	cfg := testTableConfig(&fakeLister{models: []string{"new-model"}})
	cfg.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	table, err := NewTable(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	srv, err := meterd.NewServer(&meterd.Config{
		StatePath: t.TempDir() + "/state.json",
	}, meterd.WithRateSource(table))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	for _, model := range []string{"glm", "new-model"} {
		req := "POST /v1/chat/completions HTTP/1.1\r\n" +
			"Host: seller.test\r\n" +
			"Content-Type: application/json\r\n\r\n" +
			`{"model":"` + model + `","messages":[]}`
		resp, err := srv.GetPrice(
			context.Background(), &pricesrpc.GetPriceRequest{
				HttpRequestText: req,
				Path:            "/v1/chat/completions",
			},
		)
		if err != nil {
			t.Fatalf("GetPrice %s: %v", model, err)
		}

		want := fmt.Sprintf("model=%s ", model)
		var line string
		for _, l := range strings.Split(buf.String(), "\n") {
			if strings.Contains(l, "Model priced") &&
				strings.Contains(l, want) {

				line = l
			}
		}
		if line == "" {
			t.Fatalf("no price logged for %s in:\n%s", model,
				buf.String())
		}

		sats := fmt.Sprintf(" bundle_sats=%d", resp.PriceSats)
		if !strings.HasSuffix(line, sats) {
			t.Fatalf("logged %q, meterd quotes %d sats", line,
				resp.PriceSats)
		}

		tokens := fmt.Sprintf(" bundle_tokens=%d ",
			table.BundleTokens(model))
		if !strings.Contains(line, tokens) {
			t.Fatalf("logged %q, want%s", line, tokens)
		}
	}
}
