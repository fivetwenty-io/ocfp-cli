package commands

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/ui"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// What teardown removes at Cloudflare, in words for its plan and its messages.
const (
	kindDNSRecord = "DNS record"
	kindTunnel    = "Cloudflare tunnel"
)

// newCloudflareClient builds the client teardown deletes records with. Tests
// replace it.
//
//nolint:gochecknoglobals // test seam
var newCloudflareClient = func(token string) *cloudflare.Client { return cloudflare.NewClient(token, nil) }

// tunnelEntries names what teardownCloudflare removes, or nothing when the
// bloc has no tunnel configured.
func (m *TeardownManager) tunnelEntries() []*ResourceToDelete {
	if m.config == nil || !config.CloudflareEnabled(m.config.Cloudflare) {
		return nil
	}

	cf := m.config.Cloudflare

	var entries []*ResourceToDelete

	for _, name := range []string{"*." + cf.AppsDomain, "*." + cf.SystemDomain, cf.SSHHostname} {
		if name != "" && name != "*." {
			entries = append(entries, &ResourceToDelete{Type: kindDNSRecord, Name: name})
		}
	}

	return append(entries, &ResourceToDelete{Type: kindTunnel, Name: "of bloc " + m.options.BlocName})
}

// ingressEntries names what teardownIngressDNS removes, or nothing when the
// bloc's ingress isn't tailscale.
func (m *TeardownManager) ingressEntries() []*ResourceToDelete {
	if m.config == nil || config.ResolveIngressProvider(m.config) != config.IngressProviderTailscale {
		return nil
	}

	cf := m.config.Cloudflare
	if cf == nil || cf.Zone == "" || m.config.FQDNs == nil || m.config.FQDNs.Base == "" {
		logger.Get().Warn("ingress teardown skipped: zone or fqdns.base unset")

		return nil
	}

	base := m.config.FQDNs.Base

	return []*ResourceToDelete{{Type: kindDNSRecord, Name: base}, {Type: kindDNSRecord, Name: "*." + base}}
}

// dnsSection is the part of the plan that names the DNS records and the
// tunnel. They come from the bloc's config, so some may not exist.
func dnsSection(entries []*ResourceToDelete) ui.Section {
	rows := make([][]string, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, []string{entry.Type, entry.Name})
	}

	return ui.Section{
		Title:   fmt.Sprintf("Removed at Cloudflare if they exist (%d)", len(entries)),
		Headers: []string{"TYPE", "NAME"},
		Rows:    rows,
	}
}

// removeDNS removes the bloc's DNS records and its tunnel, and returns the
// ones it couldn't delete. None of them stops the rest of the teardown.
func (m *TeardownManager) removeDNS(ctx context.Context) []*ResourceToDelete {
	return append(m.teardownCloudflare(ctx), m.teardownIngressDNS(ctx)...)
}

// leaveInPlace records entries that teardown has no way to remove.
func (m *TeardownManager) leaveInPlace(entries []*ResourceToDelete, reason string) {
	m.skipped = append(m.skipped, entries...)

	logger.Get().Warnf("Left in place because %s: %s", reason, nameResources(entries))

	_, _ = fmt.Fprintf(os.Stderr, "  ⚠️  Left in place because %s: %s\n", reason, nameResources(entries))
}

// noteFailed reports entries whose deletion failed, and returns them.
func noteFailed(err error, entries ...*ResourceToDelete) []*ResourceToDelete {
	logger.Get().Errorw("Failed to delete", "what", nameResources(entries), "error", err)

	_, _ = fmt.Fprintf(os.Stderr, "  ✗ Failed to delete %s: %v\n", nameResources(entries), err)

	return entries
}

// teardownCloudflare deletes the bloc's tunnel DNS records and the tunnel
// itself, using identifiers persisted at bootstrap. It returns what it
// couldn't delete, and a failure never blocks the rest of the teardown.
func (m *TeardownManager) teardownCloudflare(ctx context.Context) []*ResourceToDelete {
	entries := m.tunnelEntries()
	if len(entries) == 0 {
		return nil
	}

	cf := m.config.Cloudflare

	safe := cloudflareSafe()
	if safe == nil {
		m.leaveInPlace(entries, "the vault with the tunnel's ID can't be reached")

		return nil
	}

	vp := "secret/config/" + m.options.BlocName + "/cloudflare"

	recorded, err := safe.GetAll(vp)
	if err != nil && !errors.Is(err, vault.ErrSecretNotFound) {
		logger.Get().Warnf("cloudflare teardown: %v", err)
		m.leaveInPlace(entries, "the vault with the tunnel's ID can't be read")

		return nil
	}

	tunnelID, _ := recorded["tunnel_id"].(string)

	accountID, _ := recorded["account_id"].(string)
	if tunnelID == "" || accountID == "" {
		return nil
	}

	token := vault.ResolveSecretRef(safe, cf.APIToken, cf.APITokenVaultPath)
	if token == "" {
		m.leaveInPlace(entries, "there is no Cloudflare API token")

		return nil
	}

	client := newCloudflareClient(token)
	records, tunnel := entries[:len(entries)-1], entries[len(entries)-1]

	failed := deleteRecords(ctx, client, cf.Zone, records, client.DeleteCNAME)

	derr := client.DeleteTunnel(ctx, accountID, tunnelID)
	if derr != nil {
		failed = append(failed, noteFailed(derr, tunnel)...)
	}

	// The next run finds what is left by these keys, so they go last.
	if len(failed) > 0 {
		return failed
	}

	err = safe.SetMultiple(vp, map[string]interface{}{
		"tunnel_id":    "",
		"tunnel_token": "",
		"account_id":   "",
	})
	if err != nil {
		logger.Get().Warnf("cloudflare teardown: failed to clear vault keys: %v", err)
	}

	logger.Get().Infof("Cloudflare tunnel %s torn down", tunnelID)

	return nil
}

// teardownIngressDNS deletes the tailscale-ingress A records (apex +
// wildcard). It returns what it couldn't delete, and a failure never blocks
// the rest of the teardown.
func (m *TeardownManager) teardownIngressDNS(ctx context.Context) []*ResourceToDelete {
	entries := m.ingressEntries()
	if len(entries) == 0 {
		return nil
	}

	cf := m.config.Cloudflare

	token := vault.ResolveSecretRef(cloudflareSafe(), cf.APIToken, cf.APITokenVaultPath)
	if token == "" {
		m.leaveInPlace(entries, "there is no Cloudflare API token")

		return nil
	}

	client := newCloudflareClient(token)

	return deleteRecords(ctx, client, cf.Zone, entries, client.DeleteA)
}

// deleteRecords deletes DNS records of a zone and returns the ones that
// couldn't be deleted.
func deleteRecords(ctx context.Context, client *cloudflare.Client, zone string, records []*ResourceToDelete,
	deleteRecord func(ctx context.Context, zoneID, name string) error,
) []*ResourceToDelete {
	if len(records) == 0 {
		return nil
	}

	_, zoneID, err := client.ResolveAccountAndZone(ctx, zone)
	if err != nil {
		return noteFailed(err, records...)
	}

	var failed []*ResourceToDelete

	for _, record := range records {
		if err = deleteRecord(ctx, zoneID, record.Name); err != nil {
			failed = append(failed, noteFailed(err, record)...)
		}
	}

	return failed
}

// cloudflareSafe builds a vault Safe from env, mirroring bootstrap's
// tailscaleSafe fallback. Returns nil (warn) when vault is unreachable.
func cloudflareSafe() vault.SafeInterface {
	client, err := vault.NewClientFromEnv()
	if err != nil {
		logger.Get().Warnf("cloudflare teardown: cannot reach vault: %v", err)

		return nil
	}

	return vault.NewSafe(client)
}
