package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/providers"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/capacity"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"go.uber.org/zap"
)

// PVEVaultProvider implements vault operations for Proxmox VE.
type PVEVaultProvider struct {
	*providers.BaseVaultProvider

	Safe        SafeInterface
	PathBuilder *PathBuilder
	logger      *zap.SugaredLogger

	// BlobstoreEndpoint is the S3-compatible endpoint URL supplied by the operator via
	// --blobstore-endpoint. When empty and BlobstoreMode is local/empty, ConfigureBlobstores
	// writes only the local-mode marker. When BlobstoreEndpoint is set, the endpoint plus
	// region/path_style flags are written to cf/blobstores/main, and credentials go to a
	// separate cf/blobstores/main/creds path.
	BlobstoreEndpoint string

	// BlobstoreMode is "local" (default) or "external". Determines whether bucket
	// creation runs and what gets written to vault.
	BlobstoreMode string

	// BlobstoreRegion is the S3 region (default "us-east-1" when empty).
	BlobstoreRegion string

	// BlobstoreAccessKey + BlobstoreSecretKey carry external-mode S3 credentials.
	// Written to a separate vault path so the config path stays secret-free.
	BlobstoreAccessKey string
	BlobstoreSecretKey string // #nosec -- field name is descriptive

	// blobstoreCACert is the PEM CA cert sourced from artifacts state (internal-ca
	// or self-signed TLS mode). Written to vault alongside endpoint/region so
	// genesis kits can pin it. Populated by ConfigureBlobstores when auto-sourcing
	// from bootstrap state; remains empty when the operator supplies flags. May
	// also be populated later, by blobstoreS3Target recovering the bloc CA from
	// vault when state's copy is missing — see blobstoreTLSMode.
	blobstoreCACert string

	// blobstoreTLSMode is the artifacts tls.mode ("internal-ca", "self-signed",
	// "disabled", or "" when unknown — e.g. a manual --blobstore-endpoint
	// override with no corresponding artifacts state) sourced alongside
	// blobstoreCACert by ConfigureBlobstores. resolveBlobstoreTLSTrust uses it
	// to decide whether a missing CA cert is recoverable from vault
	// (internal-ca) or must fall back to a logged skip-verify (everything
	// else) — it is never silently treated as internal-ca-safe.
	blobstoreTLSMode string

	// blobstoreTLSResolved marks that resolveBlobstoreTLSTrust has already run
	// for this provider instance (single blobstore-populate invocation).
	// Idempotency guard: without it, calling resolveBlobstoreTLSTrust from
	// both configureExternalBlobstore (before the CF config write) and
	// blobstoreS3Target (bucket creation) would re-attempt vault CA recovery
	// and, on the self-signed/legacy fallback path, double-log the
	// skip-verify warning.
	blobstoreTLSResolved bool

	// blobstoreAllowInsecure caches whether resolveBlobstoreTLSTrust fell back
	// to the skip-verify-with-warning path (self-signed/disabled-but-https/
	// unknown tls_mode with no CA available). Read by blobstoreS3Target when
	// building the Endpoint for bucket creation.
	blobstoreAllowInsecure bool

	// bucketEnsurer creates the blobstore buckets a written secret points at, so
	// the secret and its backing bucket are always provisioned together. nil
	// defaults to the live S3 implementation; tests inject a recording stub.
	bucketEnsurer blobstoreBucketEnsurer

	// stemcellPools lists the node's storage pools, which configureCPI reads
	// to give stemcell_storage a pool that can hold a stemcell. nil skips the
	// listing, and stemcell_storage falls back to "local".
	stemcellPools pvepool.Lister
}

// blobstoreBucketEnsurer creates blobstore buckets on the external S3 endpoint.
// Seam for tests; the production implementation calls artifacts.EnsureBuckets.
type blobstoreBucketEnsurer interface {
	EnsureBuckets(ctx context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, buckets []artifacts.BucketSpec) error
}

// s3BucketEnsurer is the live blobstoreBucketEnsurer backed by the artifacts
// package's idempotent S3 bucket creation.
type s3BucketEnsurer struct{}

func (s3BucketEnsurer) EnsureBuckets(ctx context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, buckets []artifacts.BucketSpec) error {
	return artifacts.EnsureBuckets(ctx, ep, creds, buckets)
}

// noopBucketEnsurer skips bucket creation entirely. Dry-run populate injects
// it so previewing a plan can never touch the blobstore.
type noopBucketEnsurer struct{}

func (noopBucketEnsurer) EnsureBuckets(_ context.Context, _ artifacts.Endpoint, _ artifacts.Credentials, _ []artifacts.BucketSpec) error {
	return nil
}

// NewPVEVaultProvider creates a new Proxmox VE vault provider.
func NewPVEVaultProvider(cfg *config.Config, safe SafeInterface, blocName string) *PVEVaultProvider {
	return &PVEVaultProvider{
		BaseVaultProvider: providers.NewBaseVaultProvider(cfg, blocName),
		Safe:              safe,
		PathBuilder:       NewPathBuilder(cfg, blocName),
		logger:            logger.Get(),
		bucketEnsurer:     s3BucketEnsurer{},
		stemcellPools:     pvepool.List,
	}
}

// Configure performs full vault configuration for Proxmox VE.
func (p *PVEVaultProvider) Configure(reporter providers.ProgressReporter) error {
	p.logger.Infow("Starting PVE vault configuration", "bloc", p.BlocName)

	// Track phase numbers across entire configuration (0-based for ReportPhaseStart)
	phaseIndex := 0

	// Total phases: 1 (config) + 7 (mgmt: networks, subnets, security-groups, blobstores, databases, load-balancers, fqdns)
	//               + 7 (ocf: same) + 2 (shared: certificates, public-ips) = 17
	totalPhases := 17

	// Save OCFP configuration to vault first (phase 1)
	err := p.SaveConfigToVault(reporter, phaseIndex, totalPhases)
	if err != nil {
		return fmt.Errorf("failed to save config to vault: %w", err)
	}

	phaseIndex++

	// Configure both management and OCF environments
	for _, envType := range []string{"mgmt", "ocf"} {
		err := p.configureEnvironment(envType, reporter, &phaseIndex, totalPhases)
		if err != nil {
			return err
		}
	}

	// Configure shared components
	err = p.configureSharedComponents(reporter, &phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	// Report final summary
	if reporter != nil {
		reporter.ReportFinalSummary(true, 0, totalPhases, 0)
	}

	p.logger.Infow("PVE vault configuration completed", "bloc", p.BlocName)

	return nil
}

// SaveConfigToVault saves the OCFP configuration to vault.
func (p *PVEVaultProvider) SaveConfigToVault(reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := PhaseConfig
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Info("Saving OCFP configuration to vault")

	configPath := p.PathBuilder.GetConfigPath()

	configData := map[string]any{
		"provider":        "pve",
		"bloc":            p.BlocName,
		"host":            p.Config.APIEndpoint,
		"node":            p.Config.Region,
		"network_mode":    "bridge",
		"default_bridge":  "vmbr0",
		"default_storage": "local-lvm",
	}

	err := p.Safe.SetMultiple(configPath, configData)
	if err != nil {
		return fmt.Errorf("failed to save config to vault: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureNetworks configures network settings.
func (p *PVEVaultProvider) ConfigureNetworks(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "networks-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring networks", "env_type", envType)

	// Proxmox uses bridges instead of VPCs
	networkPath := p.PathBuilder.GetNetPath(envType)

	cidr := p.Config.VPCCIDRBlock
	if p.Config.Network.CIDR != "" {
		cidr = p.Config.Network.CIDR
	}

	// dns / region are read directly by the bosh kit via
	// meta.ocfp.bosh.{dns,region} (see kits/bosh/ocfp/meta.yml) — must be
	// present even on stateless lab populates.
	dns := pveFirstNonEmpty(pveFirstDNS(p.Config.DNS), pveCIDRGateway(cidr), "1.1.1.1")
	region := p.Config.Region

	networkConfig := map[string]any{
		"type":   "bridge",
		"bridge": pveFirstNonEmpty(p.Config.Network.Name, "vmbr0"),
		"cidr":   cidr,
		"dns":    dns,
		"region": region,
	}

	err := p.Safe.SetMultiple(networkPath, networkConfig)
	if err != nil {
		return fmt.Errorf("failed to set network configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureSubnets writes per-subnet entries to vault, sourcing the parent
// CIDR, parent gateway, and availability zone from bootstrap state's `subnet`
// resources. Each subnet matching the bloc-name prefix is written to:
//
//	{subnetsPath}/{subnetName}                          → cidr, az, gateway
//	{subnetsPath}/{subnetName}/reserved-ips/{role}      → ip
//
// By default every record carries the PARENT network CIDR and gateway (the
// flat/shared-gateway subnet shape — see the in-loop comment); with
// network.subnet_records: per_subnet each record carries its own child CIDR
// and base+1 gateway instead. Either way the reserved-ips bands are derived
// from each subnet's own child CIDR, keeping the records disjoint so
// Genesis' Logical Subnet Amalgamation can merge parent-shaped records into
// one BOSH subnet spanning all three AZs.
//
// When no bootstrap state is present the method falls back to the legacy
// single-blob write so `populate` does not fail in stateless contexts.
//
//nolint:cyclop // state-driven vs legacy-fallback subnet writer; branches map to distinct vault layouts
func (p *PVEVaultProvider) ConfigureSubnets(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "subnets-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring subnets", "env_type", envType)

	// Config load already validates this; repeat it here because a Config
	// assembled without the loader reaches populate too.
	if err := config.ValidateSubnetRecords(p.Config.Network.SubnetRecords); err != nil {
		return err
	}

	perSubnetRecords := p.Config.Network.SubnetRecords == config.SubnetRecordsPerSubnet

	sm := p.loadStateManager()
	if sm == nil {
		// No state? Fall back to old behavior so populate still writes something.
		err := p.writeFallbackSubnet(envType)
		if err != nil {
			return err
		}

		if reporter != nil {
			reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
		}

		return nil
	}

	subnets, err := sm.GetResourcesByType("subnet")
	if err != nil || len(subnets) == 0 {
		err := p.writeFallbackSubnet(envType)
		if err != nil {
			return err
		}

		if reporter != nil {
			reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
		}

		return nil
	}

	if err := validateWorkloadSubnetCIDRs(p.Config, "pve vault provider: subnets", pveWorkloadSubnetCIDRs(subnets, p.BlocName)); err != nil {
		return err
	}

	subnetsPath := p.PathBuilder.GetSubnetsPath(envType)

	for _, sub := range subnets {
		if !strings.HasPrefix(sub.Name, p.BlocName+"-") {
			continue
		}

		childCIDR, _ := sub.Properties["cidr"].(string)
		az, _ := sub.Properties["availability_zone"].(string)

		if childCIDR == "" {
			continue
		}

		// PVE virtual subnets are logical carves of ONE flat parent network:
		// bridge mode adopts an existing bridge/vnet and never materializes
		// per-child L3, so the parent's gateway is the only gateway that
		// exists (docs/networking/sdn-subnet-model.md "Parent prefix wins on
		// the host"; docs/runbooks/pve/01-network-planning.md "One gateway to
		// rule the four subnets"). The subnet RECORD therefore carries the
		// PARENT CIDR and the PARENT gateway — BOSH requires the gateway
		// inside the subnet range, and a child-/N record with the parent
		// gateway would be rejected, while a per-child base+1 gateway is a
		// dead address on the wire. Genesis merges the resulting identical
		// range/gateway records into a single BOSH subnet via Logical Subnet
		// Amalgamation (CloudConfig.pm _build_logical_subnet_amalgamation),
		// preserving the per-child AZs and the DISJOINT reserved/available
		// bands, which stay derived from the child CIDR below. Networks where
		// each child does route through its own base+1 gateway opt out with
		// network.subnet_records: per_subnet, handled after the parent values.
		recordCIDR, gateway, err := p.pveSubnetRecordRange(sub.Name, sub.Properties, childCIDR, perSubnetRecords)
		if err != nil {
			return err
		}

		dns := pveFirstNonEmpty(pveFirstDNS(p.Config.DNS), gateway, "1.1.1.1")

		// Genesis consumes the bloc-relative subnet name ("ocfp-0", "infra"),
		// not the bloc-prefixed state name ("<bloc>-ocfp-0"). The bosh kit and
		// cf kit reference subnets by these short names (e.g. compilation pins
		// 'ocfp-2'). Strip the bloc prefix so the vault path matches.
		genesisName := strings.TrimPrefix(sub.Name, p.BlocName+"-")

		// network_id is the SDN/bridge identifier the bosh kit reads as the
		// subnet `id`/cloud-property. Fall back to the configured bridge name.
		bridgeID, _ := sub.Properties["network_id"].(string)
		bridgeID = pveFirstNonEmpty(bridgeID, p.Config.Network.Name, "vmbr0")

		subnetPath := filepath.Join(subnetsPath, genesisName)
		if err := p.Safe.SetMultiple(subnetPath, map[string]any{
			"cidr":       recordCIDR,
			"cidr_block": recordCIDR,
			"az":         az,
			"gateway":    gateway,
			"dns":        dns,
			"id":         bridgeID,
		}); err != nil {
			return fmt.Errorf("failed to write subnet %s: %w", genesisName, err)
		}

		if subnetNum, ok := pveWorkloadSubnetIndex(genesisName); ok {
			// Workload (ocfp-*) subnets: reserved-ips computed entirely from
			// this subnet's own CHILD CIDR plus the per-tier assignment table
			// (internal/vault/pve_reserved_ips.go), NOT from bootstrap
			// state. The child-derived bands are what keeps the records
			// disjoint inside the shared parent range — Genesis' LSA merge
			// recomputes the amalgamated reserved set from them. mgmt and ocf
			// likewise get DISJOINT reserved-ips on a shared subnet —
			// bootstrap's tier-blind reserved_<name>_* state outputs are no
			// longer consulted here (see plans/pve-tiered-reserved-ip-map.md).
			err := p.writeTieredReservedIPs(childCIDR, envType, subnetNum, genesisName, subnetPath)
			if err != nil {
				return err
			}
		} else {
			// Infra subnet: unchanged behavior. Role-keyed reserved IPs
			// (reserved_{name}_{role}_ip) for kits that resolve IPs by role
			// name, sourced from bootstrap state as before — the infra
			// subnet's bastion/director/shield/blacksmith placement is out
			// of scope for the tiered-map change (plan: "Infra subnet keeps
			// its existing layout/behavior").
			roleKeys, err := p.writeReservedIPs(sm, subnetPath, sub.Name)
			if err != nil {
				return err
			}

			if len(roleKeys) > 0 {
				reservedPath := filepath.Join(subnetPath, "reserved-ips")

				err := p.Safe.SetMultiple(reservedPath, roleKeys)
				if err != nil {
					return fmt.Errorf("failed to write reserved-ip keys for %s: %w", genesisName, err)
				}
			}
		}
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureReservedIPs writes ONLY the reserved-ips vault paths for both
// mgmt and ocf -- never the subnet skeleton (cidr/az/gateway/dns/id), the
// subnets marker, or any other part of the configuration tree. Reached
// PVE-only, through a *PVEVaultProvider type assertion at the call sites
// (populate's reserved-ips phase, and the reserved-ips migrate/status
// commands) rather than the shared VaultProvider interface, because the
// tiered/role-keyed writers it drives (writeTieredReservedIPs,
// writeReservedIPs, writeFallbackReservedIPs) exist only on this provider.
func (p *PVEVaultProvider) ConfigureReservedIPs(reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := PhaseReservedIPs
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring reserved IPs", "bloc", p.BlocName)

	for _, envType := range []string{"mgmt", "ocf"} {
		if err := p.configureReservedIPsForEnv(envType); err != nil {
			return err
		}
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// configureReservedIPsForEnv writes the reserved-ips paths for one
// environment (mgmt or ocf). Mirrors ConfigureSubnets' per-subnet dispatch
// (state-driven tiered/role-keyed writers, or the stateless fallback) but
// omits every write ConfigureSubnets makes outside reserved-ips.
func (p *PVEVaultProvider) configureReservedIPsForEnv(envType string) error {
	sm := p.loadStateManager()
	if sm == nil {
		return p.writeFallbackReservedIPs(envType)
	}

	subnets, err := sm.GetResourcesByType("subnet")
	if err != nil || len(subnets) == 0 {
		return p.writeFallbackReservedIPs(envType)
	}

	if err := validateWorkloadSubnetCIDRs(p.Config, "pve vault provider: reserved-ips", pveWorkloadSubnetCIDRs(subnets, p.BlocName)); err != nil {
		return err
	}

	subnetsPath := p.PathBuilder.GetSubnetsPath(envType)

	for _, sub := range subnets {
		if !strings.HasPrefix(sub.Name, p.BlocName+"-") {
			continue
		}

		cidr, _ := sub.Properties["cidr"].(string)
		if cidr == "" {
			continue
		}

		genesisName := strings.TrimPrefix(sub.Name, p.BlocName+"-")
		subnetPath := filepath.Join(subnetsPath, genesisName)

		if subnetNum, ok := pveWorkloadSubnetIndex(genesisName); ok {
			if err := p.writeTieredReservedIPs(cidr, envType, subnetNum, genesisName, subnetPath); err != nil {
				return err
			}

			continue
		}

		roleKeys, err := p.writeReservedIPs(sm, subnetPath, sub.Name)
		if err != nil {
			return err
		}

		if len(roleKeys) == 0 {
			continue
		}

		reservedPath := filepath.Join(subnetPath, "reserved-ips")

		// Deliberately a partial write, not setCompleteRecord: roleKeys is
		// assembled from whatever reserved_*_ip outputs bootstrap state
		// happens to hold, so a key missing from it is not evidence the
		// derivation retired that role — it may just be a stale state file.
		if err := p.Safe.SetMultiple(reservedPath, roleKeys); err != nil {
			return fmt.Errorf("failed to write reserved-ip keys for %s: %w", genesisName, err)
		}
	}

	return nil
}

// pveWorkloadSubnetPrefix is the genesis-name prefix identifying a PVE
// workload subnet ("ocfp-0", "ocfp-1", "ocfp-2"), as opposed to the infra
// subnet (bare "infra").
const pveWorkloadSubnetPrefix = "ocfp-"

// pveWorkloadSubnetIndex extracts the AZ index from a workload subnet's
// genesis name ("ocfp-2" -> 2, true). Returns (0, false) for names that
// don't match the "ocfp-N" pattern (e.g. "infra"), so callers can branch on
// the infra-vs-workload distinction with one call.
func pveWorkloadSubnetIndex(genesisName string) (int, bool) {
	if !strings.HasPrefix(genesisName, pveWorkloadSubnetPrefix) {
		return 0, false
	}

	idx, err := strconv.Atoi(strings.TrimPrefix(genesisName, pveWorkloadSubnetPrefix))
	if err != nil || idx < 0 {
		return 0, false
	}

	return idx, true
}

// pveWorkloadSubnetCIDRs extracts the ocfp/workload subnet CIDRs from a
// bloc's bootstrap-state subnet resources, for validateWorkloadSubnetCIDRs.
// Mirrors the same bloc-prefix/genesis-name/workload-index filtering
// ConfigureSubnets and configureReservedIPsForEnv apply in their own
// per-subnet loops, so the pre-loop enforcement check and the loop it
// guards can never disagree about which resources count as workload
// subnets.
func pveWorkloadSubnetCIDRs(subnets []*state.Resource, blocName string) []string {
	cidrs := make([]string, 0, len(subnets))

	for _, sub := range subnets {
		if !strings.HasPrefix(sub.Name, blocName+"-") {
			continue
		}

		genesisName := strings.TrimPrefix(sub.Name, blocName+"-")
		if _, ok := pveWorkloadSubnetIndex(genesisName); !ok {
			continue
		}

		cidr, _ := sub.Properties["cidr"].(string)
		if cidr == "" {
			continue
		}

		cidrs = append(cidrs, cidr)
	}

	return cidrs
}

// writeTieredReservedIPs writes the genesis-consumed reserved-ips block for a
// workload (ocfp-*) subnet, computed entirely from the subnet's own CIDR plus
// the per-tier assignment table (reservedIPsForSubnet) — the STACKIT
// architecture ported to PVE. mgmt and ocf calls against the SAME cidr always
// produce disjoint keys/values (see plans/pve-tiered-reserved-ip-map.md), so
// bootstrap's tier-blind reserved_<name>_* state outputs are never consulted
// for this subnet class. director_ip/ip are written as compatibility
// aliases for bosh_ip: PVE historically exposed all three, and a kit hook
// this change cannot see may still read either alias.
func (p *PVEVaultProvider) writeTieredReservedIPs(cidr, envType string, subnetNum int, genesisName, subnetPath string) error {
	reserved, err := reservedIPsForSubnet(cidr, envType, subnetNum, p.Config, p.logger)
	if err != nil {
		return fmt.Errorf("failed to compute reserved IPs for %s/%s-%d: %w", envType, genesisName, subnetNum, err)
	}

	if boshIP, ok := reserved["bosh_ip"]; ok {
		reserved["ip"] = boshIP
		reserved["director_ip"] = boshIP
	}

	if len(reserved) == 0 {
		return nil
	}

	reservedPath := filepath.Join(subnetPath, "reserved-ips")

	// Complete write: `reserved` is the whole per-tier table for this
	// subnet, so a key the record still holds and this map omits was
	// retired from the offset table (see reserved_ip_guard.go).
	err = setCompleteRecord(p.Safe, reservedPath, reserved)
	if err != nil {
		return fmt.Errorf("failed to write reserved-ips band for %s: %w", genesisName, err)
	}

	return nil
}

// writeFallbackSubnet preserves the legacy single-blob write so vault populate
// keeps a positive marker at the subnets path when bootstrap state is absent.
//
// Also writes the canonical `subnets/ocfp-0` entry the bosh kit expects
// (cidr_block, gateway, az, id) plus reserved-ips/bosh_ip.  These are the
// keys read by kits/bosh/ocfp/meta.yml via
// `vault meta.ocfp.vault.config "/net/subnets/ocfp-0:..."` —
// without them the manifest hook fails before it can apply env yml overrides.
func (p *PVEVaultProvider) writeFallbackSubnet(envType string) error {
	subnetsPath := p.PathBuilder.GetSubnetsPath(envType)

	marker := map[string]any{
		"note": "Proxmox SDN: single vnet subnet; no bootstrap state found",
	}
	// PVE has no VPC concept, so VPCCIDRBlock is often empty. Only record a
	// parent cidr when one is actually known (prefer the configured subnet
	// CIDR) -- writing an empty cidr leaves an un-entombable placeholder.
	if c := pveFirstNonEmpty(p.Config.Network.CIDR, p.Config.VPCCIDRBlock); c != "" {
		marker["cidr"] = c
	}

	err := p.Safe.SetMultiple(subnetsPath, marker)
	if err != nil {
		return fmt.Errorf("failed to set subnet configuration: %w", err)
	}

	cidr := p.pveFallbackCIDR()

	gateway := pveCIDRGateway(cidr)
	dns := pveFirstNonEmpty(pveFirstDNS(p.Config.DNS), gateway, "1.1.1.1")
	bridgeID := pveFirstNonEmpty(p.Config.Network.Name, "vmbr0")

	// PVE single-network mode: populate ocfp-0..ocfp-2 with identical data so
	// the bosh kit's cloud-config-director hook (which hardcodes specific
	// subnet refs like 'ocfp-2' for the compilation network) resolves without
	// special-casing.  All three logical subnets share the same underlying
	// lvnet bridge — this is conventional for single-vnet PVE deployments.
	for i := range 3 {
		subnetPath := p.PathBuilder.GetSubnetPath(envType, "ocfp", i)

		// Same per-index zone keys the state-driven path assigns
		// (bootstrap.pveAZNamePrefix) and ConfigureAZs writes under
		// net/azs/{pvea,pveb,pvec}: Genesis' _set_network_azs resolves each
		// subnet's az against those records, so a node name (the old
		// all-same-AZ pveFirstAZ value) would be unresolvable — and identical
		// az values would collapse the LSA merge to a single AZ.
		az := pveAZKeyPrefix + string(rune('a'+i))

		err := p.Safe.SetMultiple(subnetPath, map[string]any{
			"cidr":       cidr,
			"cidr_block": cidr,
			"gateway":    gateway,
			"dns":        dns,
			"az":         az,
			"id":         bridgeID,
		})
		if err != nil {
			return fmt.Errorf("failed to set ocfp-%d subnet entry: %w", i, err)
		}

		// Named-role statics (bosh_ip, vault_ip, ...) and the tier's default
		// available band, computed from the shared fallback cidr plus the
		// per-tier assignment table — the same engine the state-driven path
		// uses (reservedIPsForSubnet), so mgmt/ocf disjointness holds even
		// in this degraded, no-bootstrap-state mode.
		reserved, err := p.finalizeFallbackReserved(cidr, envType, i)
		if err != nil {
			return err
		}

		reservedPath := p.PathBuilder.GetReservedIPsPath(envType, "ocfp", i)

		err = setCompleteRecord(p.Safe, reservedPath, reserved)
		if err != nil {
			return fmt.Errorf("failed to set ocfp-%d reserved-ips: %w", i, err)
		}
	}

	return nil
}

// pveFallbackCIDR resolves the CIDR the stateless-fallback subnet writers
// use: Network.CIDR when set, else the legacy VPCCIDRBlock knob.
func (p *PVEVaultProvider) pveFallbackCIDR() string {
	if p.Config.Network.CIDR != "" {
		return p.Config.Network.CIDR
	}

	return p.Config.VPCCIDRBlock
}

// finalizeFallbackReserved computes one stateless-fallback subnet's (index
// i, 0/1/2) full reserved-ips block: the tier's derived assignments, the
// director-IP compatibility aliases, and this subnet's disjoint slice of
// the available band.
//
// On PVE the three logical subnets share a single flat range in this
// stateless-fallback mode, so the tier's shared available band would let
// net-compilation (pinned to ocfp-2) and net-ocf (spanning ocfp-0/1) both
// allocate from the same IPs and collide. Carving a DISJOINT contiguous
// slice per subnet index keeps compilation clear of the workload band even
// without bootstrap state. Network.AvailableIPStart/End (absolute,
// config-driven) overrides the tier default here, applied identically
// regardless of envType — unlike network.bands.mgmt (see
// pve_reserved_ips.go), this knob predates the tiered layout and stays
// tier-blind by design.
func (p *PVEVaultProvider) finalizeFallbackReserved(cidr, envType string, i int) (map[string]any, error) {
	reserved, err := reservedIPsForSubnet(cidr, envType, i, p.Config, p.logger)
	if err != nil {
		return nil, fmt.Errorf("failed to compute fallback reserved IPs for ocfp-%d: %w", i, err)
	}

	if boshIP, ok := reserved["bosh_ip"]; ok {
		reserved["ip"] = boshIP
		reserved["director_ip"] = boshIP
	}

	defaultStart, _ := reserved["available_0"].(string)
	defaultEnd, _ := reserved["available_1"].(string)

	if start, end := pveFallbackSubnetBand(p.Config, i, defaultStart, defaultEnd); start != "" && end != "" {
		reserved["available_0"] = start
		reserved["available_1"] = end

		// The forge slices hung from the end of the tier's whole band, which
		// is now another subnet's third, so they hang again from this one's.
		unplaced, err := rehangForgeSlices(reserved, cidr, envType, i)
		if err != nil {
			return nil, fmt.Errorf("failed to compute fallback reserved IPs for ocfp-%d: %w", i, err)
		}

		if len(unplaced) > 0 {
			p.logger.Warnw("The ocf available band has no room for some forge service networks, so they get no reserved range",
				"subnet", cidr, "networks", unplaced)
		}
	}

	return reserved, nil
}

// writeFallbackReservedIPs writes only the reserved-ips portion of the
// stateless-fallback subnet layout (see writeFallbackSubnet), for callers
// that must not also write the subnet skeleton (cidr/gateway/dns/az/id) or
// the subnets marker.
func (p *PVEVaultProvider) writeFallbackReservedIPs(envType string) error {
	cidr := p.pveFallbackCIDR()

	for i := range 3 {
		reserved, err := p.finalizeFallbackReserved(cidr, envType, i)
		if err != nil {
			return err
		}

		reservedPath := p.PathBuilder.GetReservedIPsPath(envType, "ocfp", i)

		if err := setCompleteRecord(p.Safe, reservedPath, reserved); err != nil {
			return fmt.Errorf("failed to set ocfp-%d reserved-ips: %w", i, err)
		}
	}

	return nil
}

// pveFallbackSubnetBand returns the disjoint available [start,end] band for the
// stateless-fallback subnet at index i (0,1,2). Network.AvailableIPStart/End
// (absolute, config-driven, tier-blind by design — see writeFallbackSubnet)
// wins when both are set; otherwise defaultStart/defaultEnd (the calling
// tier's map-derived available band, from reservedIPsForSubnet) is used.
// Either way the resolved band is split into three contiguous, non-
// overlapping slices so each logical subnet on the shared flat range owns a
// distinct slice. This keeps net-compilation (ocfp-2) clear of net-ocf
// (ocfp-0/1) when no bootstrap state is present.
//
// Slicing uses full 32-bit IP arithmetic (see vaultIPToUint32/vaultUint32ToIP),
// so a band spanning an octet boundary (e.g. .64.240 to .65.30) still slices
// into three correct, disjoint, non-overlapping parts rather than silently
// collapsing to a shared band. Only a genuinely unsliceable band (parse
// failure, or an inverted/empty range where end <= start) falls back to
// returning the whole band to every subnet, per the documented graceful-
// degradation contract. Returns empty strings when no band can be resolved at
// all (both the override and the caller-supplied default are unset).
func pveFallbackSubnetBand(cfg *config.Config, i int, defaultStart, defaultEnd string) (string, string) {
	const subnetCount = 3

	// i is always 0/1/2 from writeFallbackSubnet's `for i := range 3`, but
	// guard explicitly since this is a package-level function: a negative or
	// out-of-range i must not reach the uint32(i) conversion below.
	if i < 0 || i >= subnetCount {
		return "", ""
	}

	start, end := cfg.Network.AvailableIPStart, cfg.Network.AvailableIPEnd
	if start == "" || end == "" {
		start, end = defaultStart, defaultEnd
	}

	if start == "" || end == "" {
		return "", ""
	}

	startVal, startOK := vaultIPToUint32(start)
	endVal, endOK := vaultIPToUint32(end)

	if !startOK || !endOK || endVal <= startVal {
		// Cannot reason about the band (parse failure, or an inverted/empty
		// range): fall back to the shared band so we still write something usable.
		return start, end
	}

	span := endVal - startVal + 1

	slice := span / subnetCount
	if slice < 1 {
		// Band too small to split; keep it shared rather than emit an empty slice.
		return start, end
	}

	// Safe conversion: i was validated above to be in [0, subnetCount), well
	// within uint32 range.
	sliceStart := startVal + uint32(i)*slice

	sliceEnd := sliceStart + slice - 1
	if i == subnetCount-1 {
		// Last slice absorbs any remainder so the full band is covered.
		sliceEnd = endVal
	}

	return vaultUint32ToIP(sliceStart), vaultUint32ToIP(sliceEnd)
}

// vaultIPToUint32 parses an IPv4 dotted-quad string into its big-endian
// uint32 representation, returning ok=false for anything that isn't a valid
// IPv4 address. This is a small local copy of internal/bootstrap's
// ipToUint32: internal/bootstrap already imports internal/vault (for
// artifacts/state helpers), so importing bootstrap here would create an
// import cycle.
func vaultIPToUint32(ip string) (uint32, bool) {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return 0, false
	}

	v4 := parsed.To4()
	if v4 == nil {
		return 0, false
	}

	const (
		octetShift24 = 24
		octetShift16 = 16
		octetShift8  = 8
	)

	return uint32(v4[0])<<octetShift24 | uint32(v4[1])<<octetShift16 | uint32(v4[2])<<octetShift8 | uint32(v4[3]), true
}

// vaultUint32ToIP is the inverse of vaultIPToUint32: it renders a big-endian
// uint32 as a dotted-quad IPv4 string.
func vaultUint32ToIP(n uint32) string {
	const (
		octetShift24 = 24
		octetShift16 = 16
		octetShift8  = 8
		octetMask    = 0xFF
	)

	return net.IPv4(byte(n>>octetShift24&octetMask), byte(n>>octetShift16&octetMask), byte(n>>octetShift8&octetMask), byte(n&octetMask)).String()
}

// pveFirstDNS returns the first DNS entry from a slice, or "" if the slice is empty.
func pveFirstDNS(dns []string) string {
	if len(dns) == 0 {
		return ""
	}

	return dns[0]
}

// pveSubnetRecordRange picks the CIDR and gateway a PVE subnet record
// carries: the parent network's by default, or the subnet's own child CIDR
// and its base+1 gateway under network.subnet_records: per_subnet.
func (p *PVEVaultProvider) pveSubnetRecordRange(name string, props map[string]any, childCIDR string, perSubnet bool) (string, string, error) {
	parentCIDR, _ := props["parent_cidr"].(string)
	if parentCIDR == "" {
		// State predating the parent_cidr property, or a hand-built
		// resource: the configured network CIDR is the same parent.
		parentCIDR = pveFirstNonEmpty(p.Config.Network.CIDR, p.Config.VPCCIDRBlock, childCIDR)
	}

	// Bootstrap state already records the parent gateway per virtual
	// subnet (network.go addVirtualSubnetToState → CIDRGatewayIP(parent)),
	// which is what the bastion boots with; derive it from the parent
	// CIDR only when state carries no gateway.
	gateway, _ := props["gateway"].(string)
	if gateway == "" {
		gateway = pveCIDRGateway(parentCIDR)
	}

	recordCIDR := parentCIDR

	if perSubnet {
		// network.subnet_records: per_subnet — each subnet routes through
		// its own gateway (base+1 of its own CIDR), so the record carries
		// the child CIDR and that gateway instead of the parent's.
		recordCIDR = childCIDR

		gateway = pveCIDRGateway(childCIDR)
		if gateway == "" {
			return "", "", fmt.Errorf("subnet %s: cannot derive a gateway from cidr %q", name, childCIDR)
		}
	}

	return recordCIDR, gateway, nil
}

// pveCIDRGateway returns the conventional gateway IP for a CIDR: the first
// host after the network base ("10.64.64.0/18" -> "10.64.64.1",
// "10.61.148.64/26" -> "10.61.148.65").  Returns "" on parse failure.
// Mirrors internal/bootstrap's CIDRGatewayIP (base + 1), which bootstrap's
// SDN subnet creation uses for the same subnets; importing bootstrap here
// would create an import cycle (see vaultIPToUint32).
func pveCIDRGateway(cidr string) string {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil || ipnet == nil {
		return ""
	}

	base, ok := vaultIPToUint32(ipnet.IP.Mask(ipnet.Mask).String())
	if !ok {
		return ""
	}

	return vaultUint32ToIP(base + 1)
}

// writeReservedIPs iterates bootstrap state outputs looking for keys of the
// form `reserved_{subnetName}_{role}_ip` and writes each non-empty value to
// `{subnetPath}/reserved-ips/{role}` so genesis kits can resolve reserved IPs
// by role name. State outputs are the canonical source — they are populated
// by bootstrap.compute when subnets are reserved.
// writeReservedIPs writes each `reserved_{subnet}_{role}_ip` state output to its
// per-role sub-path (reserved-ips/{role}:ip) for role-lookup consumers, and
// returns the `{role}_ip` KEY map for the caller to merge into the reserved-ips
// secret — the key form (reserved-ips:doomsday_ip, reserved-ips:vault_ip, ...)
// is what the genesis kits actually read. Returns an empty map when state has no
// matching outputs.
func (p *PVEVaultProvider) writeReservedIPs(sm *state.Manager, subnetPath, subnetName string) (map[string]any, error) {
	roleKeys := map[string]any{}

	current := sm.Current()
	if current == nil || len(current.Outputs) == 0 {
		return roleKeys, nil
	}

	prefix := "reserved_" + subnetName + "_"
	suffix := "_ip"

	for key, val := range current.Outputs {
		if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, suffix) {
			continue
		}

		role := strings.TrimSuffix(strings.TrimPrefix(key, prefix), suffix)
		if role == "" {
			continue
		}

		ip, ok := val.(string)
		if !ok || ip == "" {
			continue
		}

		roleKeys[role+"_ip"] = ip

		rolePath := filepath.Join(subnetPath, "reserved-ips", role)

		err := p.Safe.SetMultiple(rolePath, map[string]any{
			"ip": ip,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to write reserved IP for %s/%s: %w", subnetName, role, err)
		}
	}

	return roleKeys, nil
}

// loadStateManager loads the bloc's bootstrap state, returning nil on any
// failure so callers can fall through to stateless behavior.
func (p *PVEVaultProvider) loadStateManager() *state.Manager {
	stateDir, err := state.GetStateDir(p.BlocName)
	if err != nil {
		return nil
	}

	sm, err := state.NewManager(stateDir)
	if err != nil {
		return nil
	}

	if _, err := sm.Load(p.BlocName); err != nil {
		return nil
	}

	return sm
}

// ConfigureSecurityGroups configures security group settings.
func (p *PVEVaultProvider) ConfigureSecurityGroups(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "security-groups-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring security groups", "env_type", envType)

	// Proxmox uses firewall groups at cluster level
	sgPath := p.PathBuilder.GetSecurityGroupsPath(envType)

	sgConfig := map[string]any{
		"type":        "firewall_group",
		"description": fmt.Sprintf("Security group for %s environment", envType),
	}

	err := p.Safe.SetMultiple(sgPath, sgConfig)
	if err != nil {
		return fmt.Errorf("failed to set security group configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureBlobstores writes blobstore configuration to vault.
//
// Two modes are honored:
//
//   - local (default): writes only `mode: local` and `status: configured` to
//     cf/blobstores/main. No endpoint, region, or credentials are written.
//
//   - external: writes mode, endpoint, region, and path_style to
//     cf/blobstores/main. Credentials go to cf/blobstores/main/creds so the
//     config path stays free of secrets. Empty endpoint in external mode
//     surfaces an error rather than writing a half-configured entry.
//
// Path mirrors AWS cf/blobstores/main naming for kit compatibility.
func (p *PVEVaultProvider) ConfigureBlobstores(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "blobstores-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	mode := p.resolveBlobstoreMode()

	// src is non-nil only on the auto-sourced-from-state path (below); it
	// gates the writeArtifactsMeta call after configureExternalBlobstore
	// succeeds. Flag-driven external mode (operator passed --blobstore-endpoint
	// directly) has no backing artifacts state to source metadata from, so it
	// intentionally does not write secret/ocfp/{bloc}/artifacts.
	var src *ArtifactsBlobstoreSource

	// When the operator supplied no explicit blobstore flags, try to auto-source
	// the endpoint + credentials + CA from bootstrap state's artifacts resource.
	// This is the common case on a clean run: `ocfp vault populate` (on the
	// bastion) promotes to external mode from state with no flags required.
	if mode == "local" && p.BlobstoreEndpoint == "" {
		var err error

		src, err = ConfigureBlobstoresFromArtifactsState(p.loadStateManager(), p.BlocName)
		if err != nil {
			p.logger.Warnw("Could not load artifacts state for blobstore populate", "error", err)
		}

		if src != nil {
			p.BlobstoreEndpoint = src.Endpoint
			p.BlobstoreRegion = pveFirstNonEmpty(p.BlobstoreRegion, "us-east-1")
			p.BlobstoreAccessKey = src.AccessKey
			p.BlobstoreSecretKey = src.SecretKey
			p.blobstoreCACert = src.CACert
			p.blobstoreTLSMode = src.TLSMode
			mode = "external"

			// Endpoint URL only — credentials and CA are never logged.
			p.logger.Infow("Auto-sourced blobstore config from artifacts state",
				"env_type", envType, "endpoint", p.BlobstoreEndpoint)
		}
	}

	blobstorePath := p.PathBuilder.GetSystemBlobstorePath(envType, "cf", "main")

	switch mode {
	case "external":
		if err := p.configureExternalBlobstore(envType, blobstorePath); err != nil {
			return err
		}

		if src != nil {
			// ocfp vault populate runs ON the bastion against the bastion's own
			// inception vault, which otherwise never receives this path —
			// WriteArtifacts (the other writer of secret/ocfp/{bloc}/artifacts)
			// only runs on the workstation during bootstrap/provision. Without
			// this, scripts/blobstores' `safe get
			// secret/ocfp/<bloc>/artifacts:endpoint` finds nothing on the
			// bastion and the script exits silently.
			p.writeArtifactsMeta(src)
		}
	default:
		p.logger.Infow("Configuring local-mode blobstore (no external endpoint)", "env_type", envType)

		err := p.Safe.SetMultiple(blobstorePath, map[string]any{
			"mode":   "local",
			"status": "configured",
		})
		if err != nil {
			return fmt.Errorf("failed to set blobstore (local mode) configuration: %w", err)
		}
	}

	// In local mode, seed bosh-director blobstore meta so the manifest hook can
	// resolve `:name` / `:region` placeholders (kits/bosh/ocfp/meta.yml).  These
	// are non-functional defaults; a working blobstore still requires either
	// external mode here or an env-yml override.  External mode already writes
	// this path with real endpoint+creds via configureBOSHBlobstoreForScope.
	if envType == "mgmt" && mode != "external" {
		boshBlobPath := p.PathBuilder.GetSystemBlobstorePath(envType, "bosh", "bosh")
		region := pveFirstNonEmpty(p.BlobstoreRegion, "us-east-1")

		bucket := pveFirstNonEmpty(p.BlocName+"-bosh", "bosh-blobs")

		err := p.Safe.SetMultiple(boshBlobPath, map[string]any{
			"name":   bucket,
			"region": region,
			"mode":   mode,
		})
		if err != nil {
			return fmt.Errorf("failed to set bosh blobstore meta: %w", err)
		}
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// resolveBlobstoreMode picks the active mode, preferring an explicit operator
// choice and falling back to `external` whenever an endpoint was supplied
// (backwards compatible with the old --blobstore-endpoint-only contract).
func (p *PVEVaultProvider) resolveBlobstoreMode() string {
	if p.BlobstoreMode != "" {
		return p.BlobstoreMode
	}

	if p.BlobstoreEndpoint != "" {
		return "external"
	}

	return "local"
}

// configureExternalBlobstore writes the external-mode config + credentials.
//
// For mgmt env, it also writes the BOSH director blobstore entry at
// {bloc}/mgmt/bosh/blobstores/bosh so genesis BOSH kit can consume the same
// S3-compatible endpoint as the CF blobstore. Previously only the CF path
// was written, leaving the BOSH director blobstore unconfigured for PVE.
func (p *PVEVaultProvider) configureExternalBlobstore(envType, blobstorePath string) error {
	if p.BlobstoreEndpoint == "" {
		return errors.New("pve blobstore external mode requires --blobstore-endpoint")
	}

	// host is the endpoint's bare host (the artifacts VM private_ip on PVE);
	// the bosh director blobstore job template reads `host` rather than the
	// full endpoint URL. An endpoint with no usable host fails here, before
	// any CA recovery or vault write.
	host, err := pveBlobstoreHost(p.BlobstoreEndpoint)
	if err != nil {
		return err
	}

	// Resolve (and, for internal-ca, recover from vault) the CA cert BEFORE
	// writing any blobstore config. This must happen before the CF write
	// below, not lazily inside bucket creation: bucket creation for the CF
	// path runs after the CF config's ca_cert field is already written, so a
	// recovery that happened there instead would repair p.blobstoreCACert too
	// late for the CF entry — the CF blobstore would get no ca_cert while the
	// BOSH entry, written afterward, would get the recovered one.
	if err := p.resolveBlobstoreTLSTrust(); err != nil {
		return err
	}

	region := p.BlobstoreRegion
	if region == "" {
		region = "us-east-1"
	}

	// Bucket name follows the <bloc>-<scope>-cf convention shared with
	// ArtifactsWriter and bootstrap.artifactsBucketList.
	bucketName := fmt.Sprintf("%s-%s-cf", p.BlocName, envType)

	p.logger.Infow("Configuring external blobstore", "env_type", envType, "endpoint", p.BlobstoreEndpoint, "region", region)

	blobstoreConfig := map[string]any{
		"mode":       "external",
		"endpoint":   p.BlobstoreEndpoint,
		"host":       host,
		"region":     region,
		"path_style": true,
		"bucket":     bucketName,
		"name":       bucketName,
		"status":     "configured",
	}
	if p.blobstoreCACert != "" {
		blobstoreConfig["ca_cert"] = p.blobstoreCACert
	}

	err = p.Safe.SetMultiple(blobstorePath, blobstoreConfig)
	if err != nil {
		return fmt.Errorf("failed to set blobstore configuration: %w", err)
	}

	if p.BlobstoreAccessKey != "" || p.BlobstoreSecretKey != "" {
		credsPath := blobstorePath + "/creds"

		credsConfig := map[string]any{
			"access_key": p.BlobstoreAccessKey,
			"secret_key": p.BlobstoreSecretKey,
		}

		err = p.Safe.SetMultiple(credsPath, credsConfig)
		if err != nil {
			return fmt.Errorf("failed to set blobstore credentials: %w", err)
		}
	}

	// Create the CF blobstore bucket so the secret just written has a backing
	// bucket (atomic secret+bucket; see ensureBlobstoreBucket).
	if err := p.ensureBlobstoreBucket(bucketName); err != nil {
		return err
	}

	// The BOSH director blobstore is scoped per env: mgmt-BOSH consumes the
	// mgmt-scoped path, env-BOSH (deployed for ocf) consumes the ocf-scoped
	// path. Write the scope matching this env so both directors get a working
	// S3-compatible blobstore (RustFS/MinIO/Ceph) — previously only mgmt was.
	if err := p.configureBOSHBlobstoreForScope(envType, region); err != nil {
		return err
	}

	// SHIELD archives this tier's backups into its own bucket. The mgmt SHIELD
	// core reads the mgmt-scoped record for mgmt-tier targets and the
	// ocf-scoped record for ocf-tier targets, so both scopes get a record.
	if err := p.configureSHIELDBlobstoreForScope(envType, region); err != nil {
		return err
	}

	return nil
}

// writeArtifactsMeta re-syncs the operator/status metadata at
// secret/ocfp/{bloc}/artifacts (see artifactsMetaPath, and
// vault.ArtifactsWriter.WriteArtifacts — the workstation-side writer of the
// same path during bootstrap/provision) from state auto-sourced blobstore
// config. `ocfp vault populate` runs ON the bastion against the bastion's own
// inception vault, a vault instance WriteArtifacts never writes to — without
// this, that path stays empty there and scripts/blobstores' `safe get
// secret/ocfp/<bloc>/artifacts:endpoint` finds nothing, so the script exits
// silently on the bastion even though the blobstore itself is fully
// configured.
//
// Only called from the auto-sourced-from-state path (src != nil in
// ConfigureBlobstores); flag-driven external mode has no backing artifacts
// state to source this metadata from, so it is skipped there rather than
// written with guessed/partial values.
//
// Deliberately does NOT touch secret/ocfp/{bloc}/ca: artifacts state only
// ever carries the leaf/CA *certificate* (never the private key — see
// resolveArtifactsProvisionTLS), and a cert-only entry at the ca path risks
// being mistaken by LoadOrGenerateBlocCA's found-but-incomplete handling for
// a corrupted CA. Bastion trust in the CA instead comes from the
// bloc_ca_trust init phase installing it into the OS trust store
// (scripts/blobstores' tier-2 CA resolution).
//
// Warn-only on failure: this is status metadata, not required for the
// blobstore config itself to function, so a write failure here must not fail
// `ocfp vault populate`.
func (p *PVEVaultProvider) writeArtifactsMeta(src *ArtifactsBlobstoreSource) {
	meta := map[string]any{
		"endpoint": src.Endpoint,
		"host":     src.Host,
		"port":     src.Port,
		"tls_mode": src.TLSMode,
	}

	if src.FingerprintSHA256 != "" {
		meta["tls_fingerprint_sha256"] = src.FingerprintSHA256
	}

	if src.LeafNotAfter != "" {
		meta["tls_leaf_not_after"] = src.LeafNotAfter
	}

	if err := p.Safe.SetMultiple(artifactsMetaPath(p.BlocName), meta); err != nil {
		p.logger.Warnw("Could not write artifacts operational metadata; bastion-side tooling (scripts/blobstores) may not find the endpoint",
			"bloc", p.BlocName, "error", err)
	}
}

// resolveBlobstoreTLSTrust resolves the CA cert / skip-verify decision for
// the external blobstore endpoint exactly once per provider instance (see
// blobstoreTLSResolved), mutating p.blobstoreCACert in place when a CA is
// recovered from vault. Every reader of p.blobstoreCACert — the CF config
// write in configureExternalBlobstore, the BOSH config write in
// configureBOSHBlobstoreForScope, and the bucket-creation Endpoint built by
// blobstoreS3Target — must run after this has been called at least once, so
// they all observe the same (possibly-recovered) CA. configureExternalBlobstore
// calls it first, before any vault write, which is what makes that guarantee
// hold: without that early call, a CA recovered lazily during bucket creation
// would arrive too late for whichever config entry gets written first.
//
// Only https endpoints need TLS trust material at all; http is left
// unresolved (no CA recovery attempted, no skip-verify decision made) since
// EndpointForLookup treats http as needing no TLS material regardless of
// mode.
//
// Returns an error only for the fatal case: tls.mode=internal-ca with no CA
// cert recoverable from state or vault — run `ocfp artifacts ca` / `ocfp
// artifacts provision`. Every other mode (self-signed, disabled-but-https, or
// unknown/legacy state with no tls_mode recorded) with a missing CA cert
// falls back to blobstoreAllowInsecure=true (skip-verify) with a loud warning
// log — this provider has no operator-facing --insecure flag to gate an
// explicit opt-in on, so the log line is the acknowledgment. It is never
// silently treated as internal-ca-safe.
func (p *PVEVaultProvider) resolveBlobstoreTLSTrust() error {
	if p.blobstoreTLSResolved {
		return nil
	}

	if p.blobstoreCACert == "" && strings.HasPrefix(p.BlobstoreEndpoint, "https://") {
		switch p.blobstoreTLSMode {
		case config.ArtifactsTLSModeInternalCA:
			recovered, err := LoadBlocCA(p.Safe, p.BlocName)
			if err != nil {
				return fmt.Errorf(
					"blobstore %s: tls.mode=internal-ca but no CA cert in state or vault: %w; run `ocfp artifacts ca --bloc %s` to inspect, or `ocfp artifacts provision --bloc %s` to recover/re-mint it",
					p.BlobstoreEndpoint, err, p.BlocName, p.BlocName)
			}

			p.blobstoreCACert = recovered.CertPEM
		default:
			p.blobstoreAllowInsecure = true

			p.logger.Warnw("blobstore endpoint has no CA cert to pin; skipping TLS verification",
				"endpoint", p.BlobstoreEndpoint, "tls_mode", p.blobstoreTLSMode)
		}
	}

	p.blobstoreTLSResolved = true

	return nil
}

// blobstoreS3Target builds the S3 endpoint + credentials used to create
// blobstore buckets from the provider's resolved external-mode fields.
//
// ok is false when the endpoint or credentials are absent — bucket creation
// cannot authenticate, so callers skip it rather than fail. This is the
// normal "external mode not configured" case, not an error.
//
// When ok is true, err distinguishes two further outcomes: err == nil means
// the endpoint + TLS trust material are ready to use; err != nil means the
// endpoint/credentials ARE present but TLS trust could not be safely
// resolved (tls.mode=internal-ca with no CA cert recoverable from state or
// vault, see resolveBlobstoreTLSTrust) — callers must treat this as fatal and
// never fall back to skipping verification for internal-ca.
func (p *PVEVaultProvider) blobstoreS3Target() (artifacts.Endpoint, artifacts.Credentials, bool, error) {
	if p.BlobstoreEndpoint == "" || p.BlobstoreAccessKey == "" || p.BlobstoreSecretKey == "" {
		return artifacts.Endpoint{}, artifacts.Credentials{}, false, nil
	}

	if err := p.resolveBlobstoreTLSTrust(); err != nil {
		return artifacts.Endpoint{}, artifacts.Credentials{}, true, err
	}

	region := p.BlobstoreRegion
	if region == "" {
		region = "us-east-1"
	}

	effectiveMode := p.blobstoreTLSMode
	if p.blobstoreAllowInsecure {
		effectiveMode = config.ArtifactsTLSModeSelfSigned
	}

	ep, err := artifacts.EndpointForLookup(p.BlocName, p.BlobstoreEndpoint, effectiveMode, p.blobstoreCACert, p.blobstoreAllowInsecure)
	if err != nil {
		return artifacts.Endpoint{}, artifacts.Credentials{}, true, err
	}

	// Host is informational: the S3 client dials ep.URL, and the record
	// writers reject a hostless endpoint before any bucket is created.
	ep.Host = pveHostnameOnly(p.BlobstoreEndpoint)
	ep.Region = region

	creds := artifacts.Credentials{AccessKey: p.BlobstoreAccessKey, SecretKey: p.BlobstoreSecretKey}

	return ep, creds, true, nil
}

// ensureBlobstoreBucket creates the named bucket on the external blobstore so a
// written blobstore secret always has a backing bucket. This closes the gap
// where vault populate wrote a <bloc>-<scope>-bosh (or -cf) secret but never
// created the bucket: RustFS then lets the director's CreateMultipartUpload
// succeed against a missing bucket and fails every UploadPart with NoSuchUpload
// during CF deploy. Idempotent (already-owned buckets are fine); a no-op when
// credentials are absent. A creation failure is fatal — a secret pointing at a
// bucket that does not exist is worse than a loud failure at populate time.
func (p *PVEVaultProvider) ensureBlobstoreBucket(bucketName string) error {
	ep, creds, ok, err := p.blobstoreS3Target()
	if err != nil {
		return fmt.Errorf("ensuring blobstore bucket %q: %w", bucketName, err)
	}

	if !ok {
		return nil
	}

	ensurer := p.bucketEnsurer
	if ensurer == nil {
		ensurer = s3BucketEnsurer{}
	}

	if err := ensurer.EnsureBuckets(context.Background(), ep, creds, []artifacts.BucketSpec{{Name: bucketName}}); err != nil {
		return fmt.Errorf("ensuring blobstore bucket %q exists: %w", bucketName, err)
	}

	p.logger.Infow("Ensured blobstore bucket exists", "bucket", bucketName, "endpoint", p.BlobstoreEndpoint)

	return nil
}

// configureBOSHBlobstoreForScope writes the BOSH director's external blobstore
// config and credentials for the given scope (mgmt or ocf) so the genesis BOSH
// kit can deploy with an S3-compatible blobstore. Bucket names follow the
// <bloc>-<scope>-bosh convention. Path mirrors AWS naming convention.
func (p *PVEVaultProvider) configureBOSHBlobstoreForScope(scope, region string) error {
	// The BOSH director blobstore bucket is the one whose absence silently broke
	// CF deploy (NoSuchUpload on every compiled-release UploadPart), so the
	// record and the bucket are written together.
	return p.configureScopedBlobstore(scope, "bosh", "bosh", "bosh", "BOSH director", region)
}

// configureSHIELDBlobstoreForScope writes the SHIELD archive store config and
// credentials for the given scope (mgmt or ocf) and creates the backing
// bucket. The shield kit does not configure stores at deploy time; the
// operator creates the SHIELD store from this record after the core is
// initialized. Bucket names follow the <bloc>-<scope>-shield convention.
func (p *PVEVaultProvider) configureSHIELDBlobstoreForScope(scope, region string) error {
	return p.configureScopedBlobstore(scope, "shield", "main", "shield", "SHIELD archive", region)
}

// configureScopedBlobstore writes one <scope>/<system>/blobstores/<entry>
// record (plus /creds when credentials are set) for the <bloc>-<scope>-<suffix>
// bucket and ensures that bucket exists. label names the consumer in logs and
// errors.
func (p *PVEVaultProvider) configureScopedBlobstore(scope, system, entry, suffix, label, region string) error {
	path := p.PathBuilder.GetSystemBlobstorePath(scope, system, entry)
	bucketName := fmt.Sprintf("%s-%s-%s", p.BlocName, scope, suffix)

	host, err := pveBlobstoreHost(p.BlobstoreEndpoint)
	if err != nil {
		return err
	}

	p.logger.Infow("Configuring external "+label+" blobstore",
		"scope", scope, "endpoint", p.BlobstoreEndpoint, "region", region, "path", path)

	blobstoreConfig := map[string]any{
		"mode":       "external",
		"endpoint":   p.BlobstoreEndpoint,
		"host":       host,
		"region":     region,
		"path_style": true,
		"name":       bucketName,
		"bucket":     bucketName,
		"status":     "configured",
	}
	if p.blobstoreCACert != "" {
		blobstoreConfig["ca_cert"] = p.blobstoreCACert
	}

	err = p.Safe.SetMultiple(path, blobstoreConfig)
	if err != nil {
		return fmt.Errorf("failed to set %s blobstore configuration: %w", label, err)
	}

	if p.BlobstoreAccessKey != "" || p.BlobstoreSecretKey != "" {
		err = p.Safe.SetMultiple(path+"/creds", map[string]any{
			"access_key": p.BlobstoreAccessKey,
			"secret_key": p.BlobstoreSecretKey,
		})
		if err != nil {
			return fmt.Errorf("failed to set %s blobstore credentials: %w", label, err)
		}
	}

	// A record pointing at a bucket that does not exist is worse than a loud
	// failure at populate time, so the bucket is created alongside the record.
	if err := p.ensureBlobstoreBucket(bucketName); err != nil {
		return err
	}

	return nil
}

// ConfigureDatabases configures database settings.
func (p *PVEVaultProvider) ConfigureDatabases(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "databases-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring databases", "env_type", envType)

	// Database configuration (typically VM-based for Proxmox)
	dbPath := p.PathBuilder.GetDatabasesPath(envType)

	dbConfig := map[string]any{
		"type": "vm-based",
		"note": "Databases deployed as VMs on Proxmox",
	}

	err := p.Safe.SetMultiple(dbPath, dbConfig)
	if err != nil {
		return fmt.Errorf("failed to set database configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureLoadBalancers configures load balancer settings.
func (p *PVEVaultProvider) ConfigureLoadBalancers(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "load-balancers-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring load balancers", "env_type", envType)

	// Proxmox doesn't have native load balancers - document external requirement
	lbPath := p.PathBuilder.GetLoadBalancersPath(envType)

	lbConfig := map[string]any{
		"note":     "Proxmox requires external load balancer (HAProxy VM, MetalLB, etc.)",
		"provider": "external",
	}

	err := p.Safe.SetMultiple(lbPath, lbConfig)
	if err != nil {
		return fmt.Errorf("failed to set load balancer configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// derivedFQDNRecord builds the full fqdns record for one plane: every known
// service resolved through GetFQDN (an explicit blocs.<bloc>.fqdns.<plane>.<svc>
// value wins over the derived default) plus the descriptive env_type and base
// keys. Both the full populate and the fqdns phase read it, so they agree.
func (p *PVEVaultProvider) derivedFQDNRecord(envType string) map[string]any {
	fqdnCfg := p.Config.FQDNs
	explicit := ExplicitFQDNsForEnv(fqdnCfg, envType)

	base := fqdnCfg.Base
	if base == "" {
		base = p.Config.DomainName
	}

	// Infra-service UIs sit behind the *.system wildcard edge when an ingress
	// provider fronts the bloc (cloudflared tunnel or tailscale); derive them
	// as {svc}.system.{base}.
	systemScoped := config.SystemScoped(p.Config)

	fqdnConfig := PopulateFQDNsForEnv(envType, explicit, base, systemScoped)
	if fqdnConfig == nil {
		fqdnConfig = map[string]any{}
	}

	// Preserve the descriptive keys the PVE path has always written.
	fqdnConfig["env_type"] = envType
	if base != "" {
		fqdnConfig["base"] = base
	}

	return fqdnConfig
}

// ConfigureFQDNs configures FQDN settings.
func (p *PVEVaultProvider) ConfigureFQDNs(_envPath, envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := "fqdns-" + envType
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Infow("Configuring FQDNs", "env_type", envType)

	fqdnCfg := p.Config.FQDNs
	if fqdnCfg == nil {
		if reporter != nil {
			reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
		}

		return nil
	}

	// Store the base FQDN at the shared path (mgmt pass only), mirroring the
	// other IaaS providers.
	if fqdnCfg.Base != "" && envType == MgmtEnvType {
		err := p.Safe.Set(p.PathBuilder.GetBaseFQDNPath(), "value", fqdnCfg.Base)
		if err != nil {
			return fmt.Errorf("failed to set base FQDN: %w", err)
		}
	}

	fqdnConfig := p.derivedFQDNRecord(envType)

	err := p.Safe.SetMultiple(p.PathBuilder.GetFQDNsPath(envType), fqdnConfig)
	if err != nil {
		return fmt.Errorf("failed to set FQDN configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureCertificates configures TLS certificates.
func (p *PVEVaultProvider) ConfigureCertificates(_envPath, _envType string, reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := PhaseCertificates
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Info("Configuring certificates")

	certsPath := p.PathBuilder.GetCertsPath()

	certConfig := map[string]any{
		"provider": "letsencrypt",
		"note":     "Certificates managed via Let's Encrypt or manual import",
	}

	err := p.Safe.SetMultiple(certsPath, certConfig)
	if err != nil {
		return fmt.Errorf("failed to set certificate configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigurePublicIPs configures public IP settings.
func (p *PVEVaultProvider) ConfigurePublicIPs(reporter providers.ProgressReporter, phaseNum, totalPhases int) error {
	phaseName := PhasePublicIPs
	phaseStart := time.Now()

	if reporter != nil {
		reporter.ReportPhaseStart(phaseName, phaseNum, totalPhases)
	}

	p.logger.Info("Configuring public IPs")

	publicIPPath := p.PathBuilder.GetPublicIPsPath()

	// Write a pending marker so downstream consumers can detect unconfigured state
	// with a single key check ("status" == "pending"). PVE has no IaaS-managed
	// floating IPs; the operator must allocate them externally. The "provider"
	// key records that fact without conflicting with the AWS status semantics.
	publicIPConfig := map[string]any{
		"status":   PublicIPStatusPending,
		"provider": "external",
	}

	err := p.Safe.SetMultiple(publicIPPath, publicIPConfig)
	if err != nil {
		return fmt.Errorf("failed to set public IP configuration: %w", err)
	}

	if reporter != nil {
		reporter.ReportPhaseComplete(phaseName, time.Since(phaseStart))
	}

	return nil
}

// ConfigureIAAS configures IAAS settings (implements VaultProvider interface).
func (p *PVEVaultProvider) ConfigureIAAS(envPath, envType string, reporter providers.ProgressReporter, phaseNum *int, totalPhases int) error {
	// IAAS configuration is handled by ConfigureNetworks for Proxmox VE
	return p.ConfigureNetworks(envPath, envType, reporter, *phaseNum, totalPhases)
}

// GetProviderName returns the provider name.
func (p *PVEVaultProvider) GetProviderName() string {
	return "pve"
}

// configureEnvironment configures vault paths for a specific environment type.
func (p *PVEVaultProvider) configureEnvironment(envType string, reporter providers.ProgressReporter, phaseIndex *int, totalPhases int) error {
	envPath := p.PathBuilder.GetEnvironmentPath(envType)

	// Configure networks
	err := p.ConfigureNetworks(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure subnets (minimal for Proxmox - bridges don't have native subnets)
	err = p.ConfigureSubnets(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure security groups
	err = p.ConfigureSecurityGroups(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure blobstores (external for Proxmox; skipped when BlobstoreEndpoint is empty)
	err = p.ConfigureBlobstores(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure databases
	err = p.ConfigureDatabases(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure load balancers (external for Proxmox)
	err = p.ConfigureLoadBalancers(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure FQDNs
	err = p.ConfigureFQDNs(envPath, envType, reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure CPI credentials for this environment
	err = p.configureCPI(envType)
	if err != nil {
		return fmt.Errorf("failed to configure CPI for %s: %w", envType, err)
	}

	// Configure availability zones (Proxmox nodes as AZ entries)
	err = p.ConfigureAZs(envType)
	if err != nil {
		return fmt.Errorf("failed to configure AZs for %s: %w", envType, err)
	}

	return nil
}

// configureCPI writes Proxmox VE CPI credentials to vault.
//
// Path: secret/config/{bloc}/{envType}/cpi/pve
//
// Auth mode selection (mutually exclusive):
//   - API token auth: Config.AuthToken (token_id) + Config.TokenSecret (token_secret) both set.
//     Writes token_id and token_secret. Does NOT write username or password.
//   - User/password auth: Config.Username + Config.Password both set, AuthToken empty.
//     Writes username and password. Does NOT write token_id or token_secret.
//
// Common fields written in both modes:
//   - host   — PVE API host (Config.CPIHost when set, else Config.APIEndpoint)
//   - node   — Primary Proxmox node name (Config.Region)
//   - status — literal "configured"
//
// Returns an error when host is empty, or when neither auth mode is fully configured.
// Config.Password is never aliased as token_secret; use Config.TokenSecret explicitly.
func (p *PVEVaultProvider) configureCPI(envType string) error {
	p.logger.Infow("Configuring PVE CPI credentials", "env_type", envType)

	host := p.Config.APIEndpoint
	if host == "" {
		return errors.New("pve configureCPI: api_endpoint (host) is required but not set in config")
	}

	node := p.Config.Region
	cpiPath := p.PathBuilder.GetEnvironmentPath(envType) + "/cpi/pve"

	apiTokenMode := p.Config.AuthToken != "" && p.Config.TokenSecret != ""
	userPassMode := p.Config.Username != "" && p.Config.Password != "" && p.Config.AuthToken == ""

	if !apiTokenMode && !userPassMode {
		return errors.New("pve configureCPI: no complete auth configuration found; set (auth_token + token_secret) for API token auth or (username + password) for user/password auth")
	}

	// All PVE CPI keys read by ~/src/kits/bosh/ocfp/pve/base.yml under
	// `meta.ocfp.cpi.*`.  The kit reads these directly via `(( vault ... ))`
	// (no spruce default), so every key must be present even when the
	// operator wants the env yml's params.* override to win.
	// All values are written as strings because spruce's (( vault ... )) operator
	// requires string-typed leaves; numeric or boolean JSON values surface as
	// "is not a string" during manifest rendering.
	//
	// host is stored as bare hostname (no scheme, no port) because the
	// bosh-proxmox-cpi-release Go client concatenates "https://" + host + ":" +
	// port internally — a stored URL would double-prefix.
	//
	// Storage classification (R3-10 matrix):
	//   disk_storage candidates determine storage_backend and disk_format.
	//   Shared backends:  rbd, cephfs, nfs, cifs, glusterfs, pbs → storage_backend=shared
	//   Local backends:   lvm, lvmthin, zfspool, dir, btrfs      → storage_backend=block
	//   dir is special:   storage_backend=dir
	//   zfspool requires: disk_format=raw (qcow2 unsupported on block devices)
	//   All others:       disk_format=qcow2
	vmStorage := pveCPIVMStorage(p.Config)
	diskStorage := pveCPIDiskStorage(p.Config)
	// Decision D1: resolve cf_max_in_flight via config → pvesh query → default 12.
	// A nil querier is passed here so the query step is always skipped during
	// vault populate (no PVE API credentials are available at that point; the
	// config value or the default is always sufficient). Operators who want the
	// live-derived value should set cf_max_in_flight in the bloc config explicitly.
	cfMaxInFlight := pveCFMaxInFlight(p.Config)
	// cpi_host, when set, replaces only the host record; the port still
	// follows api_endpoint.
	cpiHost := pveHostnameOnly(host)
	if override := strings.TrimSpace(p.Config.CPIHost); override != "" {
		cpiHost = pveHostnameOnly(override)
		if cpiHost == "" {
			return fmt.Errorf("pve configureCPI: cpi_host %q has no host part", override)
		}
	} else if cpiHost == "" {
		return fmt.Errorf("pve configureCPI: api_endpoint %q has no host part", host)
	}

	cpiPort, err := pveEndpointPort(host)
	if err != nil {
		return fmt.Errorf("pve configureCPI: api_endpoint: %w", err)
	}

	verify, says, err := p.cpiVerifySSL(cpiPath)
	if err != nil {
		return fmt.Errorf("pve configureCPI: %w", err)
	}

	if says != "" {
		p.logger.Warnw(says, "env_type", envType, "path", cpiPath)
	}

	cpiConfig := map[string]any{
		"cf_max_in_flight": strconv.Itoa(cfMaxInFlight),
		"disk_format":      pveDiskFormat(diskStorage, p.Config.DiskStorageType),
		"disk_storage":     diskStorage,
		"host":             cpiHost,
		"iso_storage":      pveFirstNonEmpty(p.Config.IsoStorage, "local"),
		"network_bridge":   pveFirstNonEmpty(p.Config.Network.Name, "vmbr0"),
		"node":             node,
		"port":             strconv.Itoa(cpiPort),
		"status":           "configured",
		"stemcell_storage": p.stemcellStorage(node, vmStorage),
		"storage_backend":  pveStorageBackend(diskStorage, p.Config.DiskStorageType),
		"user":             pveCPIUser(p.Config.AuthToken, p.Config.Username),
		"verify_ssl":       strconv.FormatBool(verify),
		"vm_storage":       vmStorage,
		"vmid_range_end":   strconv.Itoa(pveVMIDRangeEnd(p.Config)),
		"vmid_range_start": strconv.Itoa(pveVMIDRangeStart(p.Config)),
	}

	// password and api_token are mutually exclusive auth modes. The kit's PVE
	// CPI wiring sources only the ACTIVE mode's key from vault, so write only
	// that key — never an empty placeholder for the inactive mode. An empty
	// vault value cannot be entombed into the director's CredHub, and an unused
	// key is simply absent rather than present-and-empty.
	//
	// api_token is rendered in the bosh-proxmox-cpi-release format
	// "user@realm!tokenid=secret" so the CPI's Proxmox client can authenticate
	// directly with PVE.
	switch {
	case apiTokenMode:
		cpiConfig["token_id"] = p.Config.AuthToken
		cpiConfig["token_secret"] = p.Config.TokenSecret
		cpiConfig["api_token"] = p.Config.AuthToken + "=" + p.Config.TokenSecret
	case userPassMode:
		cpiConfig["username"] = p.Config.Username
		cpiConfig["password"] = p.Config.Password
	}

	err = p.Safe.SetMultiple(cpiPath, cpiConfig)
	if err != nil {
		return fmt.Errorf("failed to set PVE CPI configuration: %w", err)
	}

	p.logger.Infow("PVE CPI credentials configured", "env_type", envType, "path", cpiPath)

	return nil
}

// cpiVerifySSL decides whether the director's CPI verifies the certificate of
// the PVE API, and says so when that isn't what the bloc's verify_ssl says.
//
// The CPI checks the certificate against the roots of the director's own VM,
// and nothing gives it the bloc's api_ca_file. A bloc that needs that file
// for its own connections would get a director whose every call fails, so the
// record doesn't turn verifying on for it. It doesn't turn it off either,
// because that director may have got its trust in another way.
func (p *PVEVaultProvider) cpiVerifySSL(cpiPath string) (bool, string, error) {
	if !p.Config.VerifySSL || p.Config.APICAFile == "" {
		return p.Config.VerifySSL, "", nil
	}

	record, err := p.Safe.GetAll(cpiPath)
	if err != nil && !errors.Is(err, ErrSecretNotFound) {
		return false, "", fmt.Errorf("read whether the CPI verifies the certificate: %w", err)
	}

	verifies, err := strconv.ParseBool(strings.TrimSpace(fmt.Sprint(record["verify_ssl"])))
	if err == nil && verifies {
		return true, "The director's CPI goes on verifying the certificate of Proxmox VE, as its record says, but only against the roots of the director's own VM, because api_ca_file is for ocfp's own connections", nil
	}

	return false, "The director's CPI doesn't verify the certificate of Proxmox VE, because api_ca_file is for ocfp's own connections and the CPI doesn't get it", nil
}

// pveBlobstoreHost returns the bare host of a blobstore endpoint for the
// `host` field of a blobstore record. An endpoint with no usable host, such as
// one whose port is not numeric or that contains a space, is an error naming
// the endpoint, so no record is written with an empty host.
func pveBlobstoreHost(endpoint string) (string, error) {
	host := pveHostnameOnly(endpoint)
	if host == "" {
		return "", fmt.Errorf("pve blobstore: endpoint %q has no usable host part", endpoint)
	}

	return host, nil
}

// pveHostnameOnly reduces an endpoint to its bare host. Scheme, user info,
// port, path, query, and fragment are dropped, so "https://pve.example.com:8006/"
// becomes "pve.example.com". A bracketed IPv6 literal keeps its brackets
// ("https://[fd00::1]:8006" becomes "[fd00::1]"), and an unbracketed IPv6
// literal is returned as is. An endpoint with no host part, or one that does
// not parse, yields "".
func pveHostnameOnly(endpoint string) string {
	u, bare, ok := pveParseEndpoint(endpoint)
	if !ok {
		return ""
	}

	host := u.Hostname()
	if strings.Contains(host, ":") && !bare {
		return "[" + host + "]"
	}

	return host
}

// pveDefaultAPIPort is the port the PVE API listens on when the endpoint names
// none.
const pveDefaultAPIPort = 8006

// pveEndpointPort returns the PVE API port from the endpoint. An endpoint with
// no port gets the standard 8006. An explicit port that is not a number in
// 1-65535, or an endpoint that does not parse, is an error naming the endpoint,
// so a typo is reported instead of quietly pointing the CPI at 8006.
func pveEndpointPort(endpoint string) (int, error) {
	const maxPort = 65535

	u, _, ok := pveParseEndpoint(endpoint)
	if !ok {
		return 0, fmt.Errorf("endpoint %q does not parse as a host and port", endpoint)
	}

	raw := u.Port()
	if raw == "" {
		return pveDefaultAPIPort, nil
	}

	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > maxPort {
		return 0, fmt.Errorf("endpoint %q has invalid port %q, want a number from 1 to %d", endpoint, raw, maxPort)
	}

	return port, nil
}

// pveParseEndpoint parses a PVE endpoint through net/url. An endpoint with no
// scheme gets "https://" prefixed first. A bare IPv6 literal in the authority
// is bracketed before parsing, because net/url would otherwise read its last
// group as a port. The bare result reports whether that bracketing happened.
func pveParseEndpoint(endpoint string) (u *url.URL, bare, ok bool) {
	raw := strings.TrimSpace(endpoint)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	raw, bare = bracketBareIPv6Authority(raw)

	u, err := url.Parse(raw)
	if err != nil {
		return nil, false, false
	}

	return u, bare, true
}

// bracketBareIPv6Authority wraps an unbracketed IPv6 host in the authority of a
// "scheme://authority/..." string in brackets, leaving everything else alone.
// It reports whether it added brackets.
func bracketBareIPv6Authority(raw string) (string, bool) {
	schemeEnd := strings.Index(raw, "://") + len("://")
	rest := raw[schemeEnd:]

	authEnd := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authEnd = i
	}

	authority := rest[:authEnd]
	userInfo, hostPort := "", authority

	if at := strings.LastIndex(authority, "@"); at >= 0 {
		userInfo, hostPort = authority[:at+1], authority[at+1:]
	}

	if strings.Count(hostPort, ":") < 2 || strings.HasPrefix(hostPort, "[") {
		return raw, false
	}

	return raw[:schemeEnd] + userInfo + "[" + hostPort + "]" + rest[authEnd:], true
}

// pveCPIUser extracts the user@realm portion from a PVE API token id
// ("user@realm!tokenName"), or returns the raw username when API tokens
// are not in use.  Defaults to "root@pam" when both are empty so the kit's
// (( vault ... :user )) lookup never resolves to an empty string.
func pveCPIUser(authToken, username string) string {
	if authToken != "" {
		for i, c := range authToken {
			if c == '!' {
				return authToken[:i]
			}
		}

		return authToken
	}

	if username != "" {
		return username
	}

	return "root@pam"
}

// pveFirstNonEmpty returns the first non-empty string from its arguments.
func pveFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}

	return ""
}

// pveCPIVMStorage resolves the effective vm_storage vault key value.
//
// Priority:
//  1. Config.VMStorage — explicit operator override (new field).
//  2. Artifacts.Data.StoragePool — legacy fallback kept for backwards compat.
//  3. "local-lvm" — conservative hardcoded default.
func pveCPIVMStorage(cfg *config.Config) string {
	if cfg.VMStorage != "" {
		return cfg.VMStorage
	}

	if cfg.Artifacts.Data.StoragePool != "" {
		return cfg.Artifacts.Data.StoragePool
	}

	return "local-lvm"
}

// pveCPIDiskStorage resolves the effective disk_storage vault key value.
//
// Priority:
//  1. Config.DiskStorage — explicit operator override (new field).
//  2. Artifacts.Data.StoragePool — legacy fallback; maps persistent-disk pool to
//     disk_storage so blocs that already configured artifacts.data.storage_pool
//     continue working without migration.
//  3. "zfs-1" — conservative hardcoded default matching Wayne-lab reference setup.
func pveCPIDiskStorage(cfg *config.Config) string {
	if cfg.DiskStorage != "" {
		return cfg.DiskStorage
	}

	if cfg.Artifacts.Data.StoragePool != "" {
		return cfg.Artifacts.Data.StoragePool
	}

	return "zfs-1"
}

// stemcellStorage resolves the stemcell_storage vault key value.
//
// The CPI uploads each stemcell as a qcow2 file with import content to
// stemcell_storage, and it refuses a block pool (lvm, lvmthin, zfspool, or
// rbd), so the key must name a file pool whose content allows import. The
// root disk pool is usually a block pool, so it is no default.
//
// Priority:
//  1. Config.StemcellStorage — explicit operator override, written as is.
//  2. vmStorage, the root disk pool, when the node reports it as an enabled,
//     active file pool whose content allows import.
//  3. The best such pool that the node reports: on a single node local
//     first and on a cluster shared first, then the one with the most free
//     space.
//  4. "local" — when the node's pools cannot be read or none can hold a
//     stemcell. The env render re-checks the pool against the node at
//     deploy time and refuses one that cannot hold a stemcell.
func (p *PVEVaultProvider) stemcellStorage(node, vmStorage string) string {
	if p.Config.StemcellStorage != "" {
		return p.Config.StemcellStorage
	}

	const fallback = "local"

	pool, reason := p.discoverStemcellPool(node, vmStorage)
	if reason != "" {
		p.logger.Warnw("Cannot pick stemcell_storage from the node's storage pools; writing the fallback, which the env render re-checks at deploy time",
			"node", node, "reason", reason, "stemcell_storage", fallback)

		return fallback
	}

	return pool
}

// discoverStemcellPool picks a pool on node that can hold a stemcell,
// keeping current when it can. It reads the pools through the API endpoint
// with the bloc config's credentials. Its reason, set when it picks none,
// never carries a credential or an error from the API.
func (p *PVEVaultProvider) discoverStemcellPool(node, current string) (string, string) {
	if p.stemcellPools == nil {
		return "", "no storage pool lister"
	}

	conn := pvepool.Conn{Host: pveHostnameOnly(p.Config.APIEndpoint), VerifySSL: p.Config.VerifySSL, CAFile: p.Config.APICAFile}

	port, err := pveEndpointPort(p.Config.APIEndpoint)
	if err != nil || conn.Host == "" {
		return "", "the api_endpoint has no usable host and port"
	}

	conn.Port = port

	if p.Config.AuthToken != "" && p.Config.TokenSecret != "" {
		conn.APIToken = p.Config.AuthToken + "=" + p.Config.TokenSecret
	} else {
		conn.Username, conn.Password = p.Config.Username, p.Config.Password
	}

	pool, err := pvepool.StemcellPool(p.stemcellPools, conn, node, "", current)

	switch {
	case errors.Is(err, pvepool.ErrNoStemcellPool):
		return "", "no enabled, active file pool whose content allows import"
	case errors.Is(err, cafile.ErrUnusable):
		return "", err.Error()
	case err != nil:
		return "", "the node's storage pools could not be listed"
	}

	return pool, ""
}

// pveStorageBackend returns the BOSH-CPI storage_backend classification for a
// PVE storage pool.
//
// When storageType is set (the PVE storage type from disk_storage_type), it is
// authoritative: shared types (rbd, cephfs, nfs, cifs, glusterfs, pbs) return
// "shared", dir returns "dir", and local block types (lvm, lvmthin, zfspool,
// btrfs) return "block". An unrecognized type falls through to the pool-name
// heuristic below, as does an empty storageType.
//
// The pool-name heuristic only recognizes names that literally are a type
// keyword. Any other name returns "block" (conservative default, suitable for
// most installs). Site-specific names such as an NFS share called after the
// cluster carry no type hint, which is why disk_storage_type exists.
//
// Source: R3-10 storage matrix; matches bosh-proxmox-cpi-release _LOCAL_DISK_TYPES.
func pveStorageBackend(poolName, storageType string) string {
	if backend, ok := pveStorageBackendForType(storageType); ok {
		return backend
	}

	if backend, ok := pveStorageBackendForType(poolName); ok {
		return backend
	}

	// Unknown pool: default to "block" (most common local install type).
	// Caller logs a warning via configureCPI summary; no error returned here
	// because the pool name may be a site-specific alias.
	return "block"
}

// pveStorageBackendForType maps a PVE storage type keyword to the CPI
// storage_backend value. The second result is false when the keyword is not a
// recognized type.
func pveStorageBackendForType(storageType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(storageType)) {
	case "rbd", "cephfs", "nfs", "cifs", "glusterfs", "pbs":
		return "shared", true
	case "dir":
		return "dir", true
	case "lvm", "lvmthin", "zfspool", "btrfs":
		return "block", true
	default:
		return "", false
	}
}

// pveDiskFormat returns the disk_format required by the given storage pool.
//
// When storageType is set (the PVE storage type from disk_storage_type), it is
// authoritative: lvm, lvmthin, zfspool, and btrfs are block backends that need
// raw, rbd images are always raw, and the file-backed types (dir, nfs, cifs,
// glusterfs, cephfs, pbs) take qcow2. An unrecognized or empty storageType
// falls through to the pool-name heuristic.
//
// The heuristic exists because pool names are site-specific aliases rather
// than type keywords (e.g. "zfs-1", "local-lvm-data"), so it matches by
// substring: any name containing lvm, zfs, or btrfs is treated as a block
// backend needing raw. All other pools default to qcow2.
//
// Source: R3-10; Wayne-lab storage-pools.yml; bosh-proxmox-cpi docs.
func pveDiskFormat(poolName, storageType string) string {
	switch strings.ToLower(strings.TrimSpace(storageType)) {
	case "lvm", "lvmthin", "zfspool", "btrfs", "rbd":
		return "raw"
	case "dir", "nfs", "cifs", "glusterfs", "cephfs", "pbs":
		return "qcow2"
	}

	name := strings.ToLower(strings.TrimSpace(poolName))
	for _, marker := range []string{"lvm", "zfs", "btrfs"} {
		if strings.Contains(name, marker) {
			return "raw"
		}
	}

	return "qcow2"
}

// pveVMIDRangeStart returns the configured VMID range start, or the default
// value 100 when the Config field is zero (unset). 100 is the lab-tested lower
// bound: it clears the PVE internal IDs (1-99) and reserved template range
// (9000+) without overlapping the OCFP lab allocation space.
func pveVMIDRangeStart(cfg *config.Config) int {
	if cfg == nil || cfg.VmidRangeStart <= 0 {
		return config.PVEVMIDDefaultStart
	}

	return cfg.VmidRangeStart
}

// pveVMIDRangeEnd returns the configured VMID range end, or the default value
// 5999 when the Config field is zero (unset). 5999 leaves the range 6000-8999
// free for operator use and keeps PVE template IDs (9000+) unreachable by the
// CPI allocator.
func pveVMIDRangeEnd(cfg *config.Config) int {
	if cfg == nil || cfg.VmidRangeEnd <= 0 {
		return config.PVEVMIDDefaultEnd
	}

	return cfg.VmidRangeEnd
}

// pveCFMaxInFlight resolves the cf_max_in_flight value written to vault.
//
// Resolution order per Decision D1:
//  1. Config.CfMaxInFlight > 0 — explicit operator override; used as-is.
//  2. Live PVE node query — not attempted here (no credentials at vault-populate
//     time); callers that have API access may pass a non-nil Querier to
//     capacity.Resolve directly.
//  3. Default 12 — sized to PVE's default storage worker thread count.
//
// The function always returns a positive integer. A nil Config is safe.
func pveCFMaxInFlight(cfg *config.Config) int {
	if cfg != nil && cfg.CfMaxInFlight > 0 {
		return cfg.CfMaxInFlight
	}

	// No live query during vault populate (no PVE credentials available).
	// Resolve with nil querier; falls straight to the default.
	resolved := capacity.Resolve(context.Background(), nil, "", 0, 0)

	return resolved.MaxInFlight
}

// pveWorkloadAZCount is the number of workload availability zones a PVE bloc
// exposes. It mirrors the ocfp-{0,1,2} workload subnets carved by
// bootstrap.createPVEVirtualSubnets (pveSubnetCount-1). The subnet layer
// assigns those subnets AZ keys "pve"+{a,b,c} (bootstrap.pveAZNamePrefix), and
// the Genesis director cloud-config hook (Director.pm _set_network_azs)
// resolves each ocfp-* subnet's az against the net/azs/<zone> entries written
// here. Keep in sync with bootstrap.pveSubnetCount / pveAZNamePrefix.
const (
	pveWorkloadAZCount = 3
	pveAZKeyPrefix     = "pve"
)

// ConfigureAZs writes the PVE workload availability zones as vault entries,
// keyed by ZONE name (pvea/pveb/pvec) — the same keys the subnet layer assigns
// to the ocfp-{0,1,2} subnets — NOT by node name.
//
// Path pattern: secret/config/{bloc}/{envType}/net/azs/{zone}
//
// Proxmox has no cloud-provider availability zones; each PVE node is an
// independent failure domain. BOSH still needs a stable set of AZ keys that the
// workload subnets reference. Genesis' _set_network_azs resolves every ocfp-*
// subnet's az ("pvea"...) against these keys; keying by node ("pve") instead
// leaves them unresolvable ("AZ pvea not found in the available AZs for the
// network"). Each zone records the node that physically backs it via node_name
// and, unless pin_az_nodes is false, pins VMs to that node via cloud_properties
// (see the in-loop comment);
// multi-node blocs spread zones across Config.Nodes round-robin, while a
// single-node bloc backs every zone with the one node.
//
// Node list source (in priority order):
//  1. Config.Nodes — round-robin backing for the zones when len > 0.
//  2. Config.Region — single backing node when Nodes is empty.
//  3. Both empty — logs a warning and returns nil (no error).
func (p *PVEVaultProvider) ConfigureAZs(envType string) error {
	p.logger.Infow("Configuring PVE AZs (workload zones)", "env_type", envType)

	// Resolve the node(s) that physically back the zones.
	nodes := p.Config.Nodes
	if len(nodes) == 0 && p.Config.Region != "" {
		nodes = []string{p.Config.Region}
	}

	if len(nodes) == 0 {
		p.logger.Warnw("No nodes configured (Nodes slice and Region are both empty), skipping AZ configuration", "env_type", envType)

		return nil
	}

	for z := range pveWorkloadAZCount {
		zone := pveAZKeyPrefix + string(rune('a'+z))
		node := nodes[z%len(nodes)]
		azPath := p.PathBuilder.GetAZPath(envType, zone)

		// index (1-based) drives Genesis' AZ naming: name = "<env>-z" . index.
		// Zone letters carry no trailing digit, so the explicit index yields
		// pvea->"<env>-z1", pveb->z2, pvec->z3, matching the kit's
		// default_cf_az and the workload subnets' az assignment.
		//
		// cloud_properties pins the zone to its backing node. Genesis'
		// _set_network_azs (Director.pm) reads this key as a JSON STRING
		// (JSON::PP-decoded into the cloud-config azs block, defaulting to
		// '{}' when absent), and BOSH merges AZ cloud_properties into the VM
		// cloud properties sent to create_vm, where the Go CPI honors
		// target_node as the highest-precedence operator pin
		// (bosh-proxmox-cpi create_vm_placement.go). target_node is chosen
		// over availability_zone + pve.placement.az_map because it works with
		// zero kit or CPI-config changes; without it every BOSH AZ carries
		// cloud_properties: {} and nothing pins a VM to its node.
		//
		// pin_az_nodes: false writes "{}" instead. The key is still written
		// because populate never deletes keys, so this is what clears a pin
		// already in vault.
		cloudProps, err := pveAZCloudProperties(p.Config.PinAZNodesEnabled(), node)
		if err != nil {
			return fmt.Errorf("failed to encode cloud_properties for zone %s: %w", zone, err)
		}

		azData := map[string]any{
			"node_name":        node,
			"index":            z + 1,
			"status":           "configured",
			"cloud_properties": cloudProps,
		}

		err = p.Safe.SetMultiple(azPath, azData)
		if err != nil {
			return fmt.Errorf("failed to set AZ entry for zone %s: %w", zone, err)
		}

		p.logger.Infow("PVE AZ entry configured", "env_type", envType, "zone", zone, "node", node, "path", azPath)
	}

	return nil
}

// pveAZCloudProperties returns the cloud_properties JSON string for a zone
// backed by node. With pinning on it carries target_node. With pinning off it
// is "{}", written rather than skipped because populate merges into existing
// records and never deletes keys, so an empty object is how a pin already in
// vault gets cleared.
func pveAZCloudProperties(pin bool, node string) (string, error) {
	props := map[string]string{}
	if pin {
		props["target_node"] = node
	}

	encoded, err := json.Marshal(props)
	if err != nil {
		return "", fmt.Errorf("marshal cloud_properties: %w", err)
	}

	return string(encoded), nil
}

// configureSharedComponents configures shared vault paths.
func (p *PVEVaultProvider) configureSharedComponents(reporter providers.ProgressReporter, phaseIndex *int, totalPhases int) error {
	// Configure certificates
	err := p.ConfigureCertificates("", "", reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	// Configure public IPs
	err = p.ConfigurePublicIPs(reporter, *phaseIndex, totalPhases)
	if err != nil {
		return err
	}

	*phaseIndex++

	return nil
}
