package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The ingress-only entry point runs the ingress part of bootstrap on its
// own, for a job on the bastion that reconciles a bloc's ingress after its
// Cloud Foundry is up. Unlike ConfigureIngressDNS, which bootstrap runs and
// which skips softly on anything missing, every function here returns an
// error that says what is wrong, so the job can refuse with it.

// ErrIngressConfig is a bloc config that lacks what the tailscale ingress
// needs.
var ErrIngressConfig = errors.New("ingress config")

// TailscaleIngress is what the tailscale ingress provider reconciles for a
// bloc: the apex and wildcard A records in Zone, and the bastion's DNAT of
// the tailnet's web ports to Origin.
type TailscaleIngress struct {
	// Zone is the Cloudflare zone that holds the records.
	Zone string

	// Base is the bloc's fqdns.base, the apex the wildcard hangs off.
	Base string

	// Origin is the host the bastion forwards the tailnet's 80 and 443 to,
	// from cloudflare.origin. It is empty when cloudflare.origin is unset,
	// and the caller then takes the static the topology reserves for
	// HAProxy, which is the only host it may name.
	Origin string
}

// TailscaleIngressOf reads the tailscale ingress of cfg. It returns an
// error wrapping ErrIngressConfig that names the first key cfg lacks of
// those it needs, which are cloudflare.zone and fqdns.base. An unset
// cloudflare.origin leaves Origin empty.
func TailscaleIngressOf(cfg *config.Config) (TailscaleIngress, error) {
	if cfg == nil {
		return TailscaleIngress{}, fmt.Errorf("%w: no bloc config", ErrIngressConfig)
	}

	var t TailscaleIngress

	if cfg.Cloudflare != nil {
		t.Zone = strings.TrimSpace(cfg.Cloudflare.Zone)
		t.Origin = originHost(cfg.Cloudflare.Origin)
	}

	if cfg.FQDNs != nil {
		t.Base = strings.TrimSpace(cfg.FQDNs.Base)
	}

	switch {
	case t.Zone == "":
		return TailscaleIngress{}, fmt.Errorf("%w: cloudflare.zone is unset", ErrIngressConfig)
	case t.Base == "":
		return TailscaleIngress{}, fmt.Errorf("%w: fqdns.base is unset", ErrIngressConfig)
	}

	return t, nil
}

// Records are the names of the A records the tailscale ingress manages.
func (t TailscaleIngress) Records() []string { return ingressRecordNames(t.Base) }

// IngressAPIToken resolves the Cloudflare API token of cfg, from the
// literal cloudflare.api_token or from the vault path in
// cloudflare.api_token_vault_path read through safe. It is empty when
// neither yields one.
func IngressAPIToken(cfg *config.Config, safe vault.SafeInterface) string {
	if cfg == nil || cfg.Cloudflare == nil {
		return ""
	}

	return vault.ResolveSecretRef(safe, cfg.Cloudflare.APIToken, cfg.Cloudflare.APITokenVaultPath)
}

// SelfTailnetIP is the first IPv4 tailnet address of the machine whose
// `tailscale status --json` output is statusJSON. It is empty when the
// output cannot be read or names none.
func SelfTailnetIP(statusJSON []byte) string {
	var status struct {
		Self struct {
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}

	err := json.Unmarshal(statusJSON, &status)
	if err != nil {
		return ""
	}

	for _, ip := range status.Self.TailscaleIPs {
		if strings.Contains(ip, ".") {
			return ip
		}
	}

	return ""
}

// IngressDNS is the part of the Cloudflare client that the records need.
type IngressDNS interface {
	ResolveAccountAndZone(ctx context.Context, zone string) (accountID, zoneID string, err error)
	UpsertA(ctx context.Context, zoneID, name, ip string) error
}

// ReconcileTailscaleRecords points each of t's records at ip, as unproxied
// A records, and stops at the first that fails.
func ReconcileTailscaleRecords(ctx context.Context, dns IngressDNS, t TailscaleIngress, ip string) error {
	_, zoneID, err := dns.ResolveAccountAndZone(ctx, t.Zone)
	if err != nil {
		return fmt.Errorf("resolve the zone %s: %w", t.Zone, err)
	}

	for _, name := range t.Records() {
		err := dns.UpsertA(ctx, zoneID, name, ip)
		if err != nil {
			return fmt.Errorf("point %s at the bastion: %w", name, err)
		}
	}

	return nil
}

// IngressTableForwards reports whether table, the bastion's listing of its
// ocfp_ingress nftables table, forwards only traffic addressed to the
// bastion itself and sends it to origin, both from the tailnet and from the
// bastion.
func IngressTableForwards(table, origin string) bool {
	if !strings.Contains(table, "fib daddr type local") || !strings.Contains(table, "hook output") {
		return false
	}

	targets := ingressDNATTarget.FindAllStringSubmatch(table, -1)
	for _, t := range targets {
		if t[1] != origin {
			return false
		}
	}

	return len(targets) > 0
}

// ingressDNATTarget matches each address the ocfp_ingress table forwards to.
var ingressDNATTarget = regexp.MustCompile(`dnat to ([0-9.]+)`)
