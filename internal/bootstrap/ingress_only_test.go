package bootstrap

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

func TestTailscaleIngressOfNamesTheMissingKey(t *testing.T) {
	t.Parallel()

	full := func() *config.Config {
		return &config.Config{
			Cloudflare: &config.CloudflareConfig{Zone: "example.org", Origin: "https://192.0.2.97:443"},
			FQDNs:      &config.FQDNConfig{Base: "y.example.org"},
		}
	}

	got, err := TailscaleIngressOf(full())
	if err != nil || got != (TailscaleIngress{Zone: "example.org", Base: "y.example.org", Origin: "192.0.2.97"}) {
		t.Fatalf("TailscaleIngressOf = %+v, %v", got, err)
	}

	if !slices.Equal(got.Records(), []string{"y.example.org", "*.y.example.org"}) {
		t.Errorf("records %q", got.Records())
	}

	for key, edit := range map[string]func(*config.Config){
		"cloudflare.zone": func(c *config.Config) { c.Cloudflare.Zone = "" },
		"fqdns.base":      func(c *config.Config) { c.FQDNs = nil },
	} {
		cfg := full()
		edit(cfg)

		_, err := TailscaleIngressOf(cfg)
		if !errors.Is(err, ErrIngressConfig) || !strings.Contains(err.Error(), key) {
			t.Errorf("without %s: %v", key, err)
		}
	}

	// An unset origin is no error: its caller derives it from the static
	// the topology reserves for HAProxy.
	cfg := full()
	cfg.Cloudflare.Origin = " "

	got, err = TailscaleIngressOf(cfg)
	if err != nil || got.Origin != "" || got.Zone != "example.org" || got.Base != "y.example.org" {
		t.Errorf("without cloudflare.origin: %+v, %v", got, err)
	}
}

func TestSelfTailnetIPReadsTheLocalMachine(t *testing.T) {
	t.Parallel()

	for status, want := range map[string]string{
		`{"Self":{"TailscaleIPs":["fd7a:115c::1","100.64.0.7"]},"Peer":{"k":{"TailscaleIPs":["100.64.0.9"]}}}`: "100.64.0.7",
		`{"Self":{"TailscaleIPs":["fd7a:115c::1"]}}`:                                                           "",
		`not json`: "",
	} {
		if got := SelfTailnetIP([]byte(status)); got != want {
			t.Errorf("SelfTailnetIP(%s) = %q, want %q", status, got, want)
		}
	}
}

type fakeIngressDNS struct {
	zoneErr, upsertErr error
	upserts            []string
}

func (f *fakeIngressDNS) ResolveAccountAndZone(context.Context, string) (string, string, error) {
	return "acct", "zone-id", f.zoneErr
}

func (f *fakeIngressDNS) UpsertA(_ context.Context, zoneID, name, ip string) error {
	f.upserts = append(f.upserts, zoneID+" "+name+" "+ip)

	return f.upsertErr
}

func TestReconcileTailscaleRecordsReportsEachFailure(t *testing.T) {
	t.Parallel()

	ing := TailscaleIngress{Zone: "example.org", Base: "y.example.org", Origin: "192.0.2.97"}

	f := &fakeIngressDNS{}

	err := ReconcileTailscaleRecords(t.Context(), f, ing, "100.64.0.7")
	if err != nil || !slices.Equal(f.upserts, []string{"zone-id y.example.org 100.64.0.7", "zone-id *.y.example.org 100.64.0.7"}) {
		t.Fatalf("upserts %q, %v", f.upserts, err)
	}

	f = &fakeIngressDNS{zoneErr: errors.New("no zone")}
	if err := ReconcileTailscaleRecords(t.Context(), f, ing, "100.64.0.7"); err == nil || len(f.upserts) != 0 {
		t.Errorf("a zone that cannot be resolved gave %v, %q", err, f.upserts)
	}

	f = &fakeIngressDNS{upsertErr: errors.New("denied")}
	if err := ReconcileTailscaleRecords(t.Context(), f, ing, "100.64.0.7"); err == nil || !strings.Contains(err.Error(), "y.example.org") || len(f.upserts) != 1 {
		t.Errorf("a failed record gave %v, %q", err, f.upserts)
	}
}

func TestIngressTableForwardsOnlyLocalTrafficToTheOrigin(t *testing.T) {
	t.Parallel()

	table := `table ip ocfp_ingress {
	chain prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		iifname "tailscale0" fib daddr type local tcp dport { 80, 443 } dnat to 192.0.2.97
	}
	chain output {
		type nat hook output priority dstnat; policy accept;
		ip daddr 100.64.0.0/10 fib daddr type local tcp dport { 80, 443 } dnat to 192.0.2.97
	}
}`

	if !IngressTableForwards(table, "192.0.2.97") {
		t.Error("the table built from the bastion's SKU does not match")
	}

	if IngressTableForwards(table, "192.0.2.98") {
		t.Error("a table that forwards elsewhere matches")
	}

	if IngressTableForwards(table, "192.0.2.9") {
		t.Error("a table that forwards to an address the origin is a prefix of matches")
	}

	if IngressTableForwards(strings.ReplaceAll(table, "fib daddr type local ", ""), "192.0.2.97") {
		t.Error("an older table that captures subnet-routed traffic matches")
	}

	prerouting, _, _ := strings.Cut(table, "\tchain output")
	if IngressTableForwards(prerouting+"}", "192.0.2.97") {
		t.Error("a table that leaves the bastion's own traffic to its tailnet address unforwarded matches")
	}
}

// TestIngressOnlyFileNamesNoClosedProduct keeps the closed product's name
// out of the ingress-only entry point.
func TestIngressOnlyFileNamesNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{"ingress_only.go", "ingress_only_test.go"} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}
