// Package config handles OCFP CLI configuration file loading, validation, and bloc management.
package config

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/netlayout"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/netvalidate"
	"github.com/fivetwenty-io/ocfp-cli/internal/security"
	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
	"github.com/spf13/viper"
)

// SupportedConfigSchema is the highest config_schema version this build
// understands. A config file may declare config_schema to require a
// minimum binary version; validate() rejects configs whose config_schema
// exceeds this value. Absent or zero always passes (older configs and
// configs that don't opt in are unaffected). Bump this constant whenever
// a config_schema-gated breaking change lands.
const SupportedConfigSchema = 1

// FQDN configuration errors.
var (
	ErrFQDNBaseInvalidType   error = yaml.NewSentinel("fqdns.base must be a string or list of strings")
	ErrFQDNBaseElementString error = yaml.NewSentinel("fqdns.base list element must be a string")
)

// ErrOcfpHomeNotFound is returned when the OCFP home directory cannot be determined.
var ErrOcfpHomeNotFound = errors.New("failed to determine OCFP home directory")

// ErrAvailableBandRemoved is returned when a config sets the removed
// network.availableBandStart/availableBandEnd keys (or their snake_case
// aliases). The single band was split into two per-layer keys so bootstrap's
// subnet layout and PVE's mgmt reserved-IP tier can be overridden independently.
var ErrAvailableBandRemoved error = yaml.NewSentinel(
	"network.availableBandStart/End was replaced by two per-layer keys: " +
		"network.bands.infra (bootstrap subnet layout) and network.bands.mgmt " +
		"(PVE reserved-IP mgmt tier). The old single key drove both; set both " +
		"new keys to preserve previous behavior",
)

// ErrEgressRangeInvalid is returned when an egress_ranges entry isn't a CIDR
// that narrows the filter, so a token could never be pinned to it.
var ErrEgressRangeInvalid = errors.New("egress_ranges entry is not a usable CIDR")

// ParseEgressRanges reads the egress_ranges setting. An empty list means
// the setting is absent and returns no ranges and no error. Each entry must
// be a CIDR, and the two ranges that match every address are refused,
// because a filter that matches everything filters nothing. The refusal
// names the setting and the entry's position, and it never echoes a
// value that isn't part of the setting.
func ParseEgressRanges(ranges []string) ([]netip.Prefix, error) {
	if len(ranges) == 0 {
		return nil, nil
	}

	out := make([]netip.Prefix, 0, len(ranges))

	for i, raw := range ranges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%w: egress_ranges[%d] %q must be a CIDR such as 203.0.113.7/32",
				ErrEgressRangeInvalid, i, raw)
		}

		if prefix.Bits() == 0 {
			return nil, fmt.Errorf("%w: egress_ranges[%d] %q matches every address, so it would not filter",
				ErrEgressRangeInvalid, i, raw)
		}

		out = append(out, prefix.Masked())
	}

	return out, nil
}

// validateCloudflareAndEgress validates the settings that the DNS challenge
// token reads: the merged Cloudflare config, the acme section, and the
// egress ranges.
func validateCloudflareAndEgress(cfg *Config) error {
	err := cfg.Cloudflare.Validate()
	if err != nil {
		return err
	}

	err = cfg.ACME.Validate(cfg.Cloudflare)
	if err != nil {
		return err
	}

	_, err = ParseEgressRanges(cfg.EgressRanges)

	return err
}

// OcfpHome returns the OCFP home directory path.
// It checks OCFP_HOME env var first, then falls back to $HOME/.ocfp.
//
// This is the pre-XDG-migration, single-flat-directory layout. It remains
// the legacy side of every dual-read fallback in this package (see
// ResolveExisting) and the override OCFP_HOME collapses ConfigHome,
// StateHome, and DataHome to when set.
func OcfpHome() string {
	if v := os.Getenv("OCFP_HOME"); v != "" {
		writeguard.Check("config.OcfpHome", v)

		return v
	}

	return LegacyHome()
}

// LegacyHome returns the pre-XDG-migration flat layout directory,
// $HOME/.ocfp, ignoring any OCFP_HOME override. OcfpHome() falls back to
// this when OCFP_HOME is unset. Callers that need to distinguish "an
// OCFP_HOME override is active" from "the legacy directory exists on disk"
// (the `ocfp migrate` command) must use this rather than OcfpHome(), since
// OcfpHome() collapses both cases together.
func LegacyHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	legacy := filepath.Join(home, ".ocfp")
	writeguard.Check("config.LegacyHome", legacy)

	return legacy
}

// xdgClassHome resolves one of the three XDG base-directory classes for
// ocfp: OCFP_HOME verbatim when set (collapsing ConfigHome, StateHome, and
// DataHome to the same single directory -- today's pre-migration behavior,
// preserved for every caller and test that sets it), else the XDG-class
// default supplied by xdgDefault (configHome, stateHome, or dataHome from
// xdg.go).
func xdgClassHome(xdgDefault func() string) string {
	if v := os.Getenv("OCFP_HOME"); v != "" {
		writeguard.Check("config.OcfpHome", v)

		return v
	}

	home := xdgDefault()
	writeguard.Check("config XDG home", home)

	return home
}

// ConfigHome returns ocfp's config-class base directory: OCFP_HOME when
// set, else $XDG_CONFIG_HOME/ocfp or the literal default ~/.config/ocfp.
func ConfigHome() string {
	return xdgClassHome(configHome)
}

// StateHome returns ocfp's state-class base directory: OCFP_HOME when set,
// else $XDG_STATE_HOME/ocfp or the literal default ~/.local/state/ocfp.
func StateHome() string {
	return xdgClassHome(stateHome)
}

// DataHome returns ocfp's data-class base directory: OCFP_HOME when set,
// else $XDG_DATA_HOME/ocfp or the literal default ~/.local/share/ocfp.
func DataHome() string {
	return xdgClassHome(dataHome)
}

// ResolveExisting is the exported dual-read entry point every home-path
// helper in this package uses to migrate off the pre-XDG ~/.ocfp layout: it
// prefers newPath, falls back to legacyPath when only that exists, and
// otherwise returns newPath as the write target for a fresh file or
// directory.
//
// Cross-package consumers still resolving paths off OcfpHome() directly
// (internal/cli, internal/commands, ...) must call this rather than
// reimplementing dual-read: it shares the single process-wide
// legacyWarnOnce gate with every other dual-read call site in this
// package, so at most one fallback warning prints per process regardless
// of which package or call site triggers it first.
func ResolveExisting(newPath, legacyPath string) (string, bool) {
	return resolveExisting(newPath, legacyPath)
}

// OcfpBlocDir returns the directory path for a specific bloc: either
// DataHome()/<bloc> or the pre-migration ~/.ocfp/<bloc>. The XDG directory
// wins only when it holds the bloc's vault, or holds other bloc content while
// neither directory holds a vault, so an empty or vault-less XDG directory
// never hides a legacy vault. A bloc with a vault in both directories is an
// error wrapping ErrBlocVaultInBothDirs, and so is a directory that cannot be
// inspected. See resolveBlocDir for the full rules.
func OcfpBlocDir(blocName string) (string, error) {
	newPath := filepath.Join(DataHome(), blocName)
	legacyPath := filepath.Join(OcfpHome(), blocName)

	return resolveBlocDir(blocName, newPath, legacyPath)
}

// OcfpSSHKeyDir returns the SSH key directory path for a specific bloc. A
// directory that holds an id_ed25519 or an id_rsa wins, so an empty XDG ssh
// directory never hides the keys in the pre-migration ~/.ocfp layout. See
// resolveSSHKeyDir for the full rules.
func OcfpSSHKeyDir(blocName string) string {
	newPath := filepath.Join(DataHome(), blocName, "ssh")
	legacyPath := filepath.Join(OcfpHome(), blocName, "ssh")

	return resolveSSHKeyDir(newPath, legacyPath)
}

// PVEDefaults holds global default PVE credentials that apply to any bloc
// whose corresponding credential field is not set. Bloc-level values always
// take precedence over these defaults.
type PVEDefaults struct {
	AuthToken   string `json:"auth_token"   mapstructure:"auth_token"   yaml:"auth_token,omitempty"`   // #nosec -- field name is descriptive, not a hardcoded secret
	TokenSecret string `json:"token_secret" mapstructure:"token_secret" yaml:"token_secret,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	Username    string `json:"username"     mapstructure:"username"     yaml:"username,omitempty"`
	Password    string `json:"password"     mapstructure:"password"     yaml:"password,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
}

// ConfigFile represents the top-level configuration file structure.
//
//revive:disable-next-line:exported stutters as config.ConfigFile but renaming would break external references
type ConfigFile struct {
	Debug      bool               `mapstructure:"debug"      yaml:"debug"`
	Verbose    bool               `mapstructure:"verbose"    yaml:"verbose"`
	PVE        *PVEDefaults       `mapstructure:"pve"        yaml:"pve,omitempty"`
	Tailscale  *TailscaleConfig   `mapstructure:"tailscale"  yaml:"tailscale,omitempty"`
	Cloudflare *CloudflareConfig  `mapstructure:"cloudflare" yaml:"cloudflare,omitempty"`
	Ingress    *IngressConfig     `mapstructure:"ingress"    yaml:"ingress,omitempty"`
	Blocs      map[string]*Config `mapstructure:"blocs"      yaml:"blocs"`
}

// Config represents a bloc configuration.
type Config struct {
	// ConfigSchema is an optional forward-compatibility guard. When set, it
	// declares the minimum config_schema version this file requires; validate()
	// fails closed if the running binary's SupportedConfigSchema is lower, so
	// operators get an actionable "upgrade ocfp" error instead of the binary
	// silently ignoring fields it doesn't understand yet. Absent/zero (the
	// default for every config written before this field existed) always
	// passes. Older, pre-guard binaries have no knowledge of this field and
	// silently ignore it (they'd still misbehave on truly new syntax) — this
	// guard only protects future binaries loading future configs.
	ConfigSchema int    `json:"config_schema,omitempty" mapstructure:"config_schema" yaml:"config_schema,omitempty"`
	Name         string `json:"name"                    mapstructure:"name"          yaml:"name,omitempty"`
	Provider     string `json:"provider"                mapstructure:"provider"      yaml:"provider,omitempty"`
	IaaS         string `json:"iaas"                    mapstructure:"iaas"          yaml:"iaas,omitempty"`
	Region       string `json:"region"                  mapstructure:"region"        yaml:"region,omitempty"`
	// Nodes lists Proxmox VE cluster nodes for multi-node AZ configuration.
	// Each entry is written as a separate vault AZ entry under net/azs/{node}.
	// PVE-specific; ignored by other providers.
	Nodes []string `json:"nodes" mapstructure:"nodes" yaml:"nodes,omitempty"`
	// Prefer snake_case to match README and user configs
	EnableSharedVPC bool   `json:"enable_shared_vpc,omitempty" mapstructure:"enable_shared_vpc" yaml:"enable_shared_vpc,omitempty"`
	HostProjectID   string `json:"host_project_id,omitempty"   mapstructure:"host_project_id"   yaml:"host_project_id,omitempty"`
	ProjectID       string `json:"project_id"                  mapstructure:"project_id"        yaml:"project_id,omitempty"`
	OrgID           string `json:"org_id"                      mapstructure:"org_id"            yaml:"org_id,omitempty"`
	AuthToken       string `json:"auth_token"                  mapstructure:"auth_token"        yaml:"auth_token,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	// TokenSecret holds the PVE API token secret for API token auth. Distinct from
	// Password, which is used only for username/password auth. When AuthToken is set,
	// TokenSecret must also be set; Password is ignored for auth purposes in that mode.
	TokenSecret           string `json:"token_secret"             mapstructure:"token_secret"             yaml:"token_secret,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	ServiceAccountToken   string `json:"service_account_token"    mapstructure:"service_account_token"    yaml:"service_account_token,omitempty"`
	ServiceAccountJSON    string `json:"service_account_json"     mapstructure:"service_account_json"     yaml:"service_account_json,omitempty"`
	ServiceAccountKeyPath string `json:"service_account_key_path" mapstructure:"service_account_key_path" yaml:"service_account_key_path,omitempty"`
	// Optional: override STACKIT API endpoint (e.g., https://iaas.api.stackit.cloud)
	APIEndpoint string `json:"api_endpoint" mapstructure:"api_endpoint" yaml:"api_endpoint,omitempty"`
	// CPIHost optionally overrides the host the PVE CPI record in vault carries,
	// for blocs whose api_endpoint is a name the directors cannot resolve (a
	// MagicDNS name, for instance). Accepts a bare hostname or IP, or a URL
	// that is reduced to one. The CPI port still comes from api_endpoint.
	// PVE-specific. With verify_ssl true, a cert issued for the api_endpoint
	// name will not match an IP given here.
	CPIHost string `json:"cpi_host" mapstructure:"cpi_host" yaml:"cpi_host,omitempty"`
	// PinAZNodes controls whether vault populate pins each PVE availability
	// zone to its backing node through target_node in the zone's
	// cloud_properties. Unset means true. When false, populate writes an empty
	// cloud_properties instead, which clears a pin already in vault. Read it
	// through PinAZNodesEnabled. PVE-specific.
	PinAZNodes *bool `json:"pin_az_nodes,omitempty" mapstructure:"pin_az_nodes" yaml:"pin_az_nodes,omitempty"`
	// VerifySSL controls TLS certificate verification for provider API calls.
	// PVE-specific. Defaults to false (skip verification) so self-signed PVE
	// certs work out of the box. Set true when targeting a PVE host with a
	// CA-signed certificate to fail-closed on cert mismatches.
	VerifySSL bool `json:"verify_ssl" mapstructure:"verify_ssl" yaml:"verify_ssl,omitempty"`
	// APICAFile optionally names a PEM file with the CA that signed the
	// certificate of the PVE API, such as Proxmox's own cluster CA. It is an
	// absolute path on the host that ocfp runs on. With verify_ssl true, the
	// certificates in it are the only ones that ocfp's own connections trust,
	// in place of the system's roots. With verify_ssl false it does nothing.
	// The director's CPI doesn't use it. PVE-specific.
	APICAFile string `json:"api_ca_file,omitempty" mapstructure:"api_ca_file" yaml:"api_ca_file,omitempty"`
	// IsoStorage is the PVE storage pool that hosts ISO content and
	// cloud-init snippets. PVE-specific. Used by snippet upload and by
	// template auto-provisioning to stage downloaded cloud images.
	IsoStorage string `json:"iso_storage" mapstructure:"iso_storage" yaml:"iso_storage,omitempty"`
	// VMStorage is the PVE storage pool used for ephemeral (root) VM disks.
	// PVE-specific. Maps to pve.vm_storage in the bosh-proxmox-cpi-release job
	// properties. When empty, configureCPI falls back to
	// Artifacts.Data.StoragePool, then to the hardcoded default "local-lvm".
	// Example: "data" (lvmthin pool), "local-lvm" (default thin LVM).
	VMStorage string `json:"vm_storage" mapstructure:"vm_storage" yaml:"vm_storage,omitempty"`
	// DiskStorage is the PVE storage pool used for persistent BOSH disks.
	// PVE-specific. Maps to pve.disk_storage in the bosh-proxmox-cpi-release job
	// properties. When empty, configureCPI falls back to
	// Artifacts.Data.StoragePool, then to the hardcoded default "zfs-1".
	// NOTE: zfspool backends require disk_format: raw — qcow2 is not supported.
	// Example: "zfs-1" (zfspool), "local-lvm" (lvmthin).
	DiskStorage string `json:"disk_storage" mapstructure:"disk_storage" yaml:"disk_storage,omitempty"`
	// DiskStorageType is the PVE storage type of DiskStorage, such as nfs, dir,
	// lvmthin, zfspool, rbd, cephfs, cifs, glusterfs, btrfs, or lvm.
	// PVE-specific and optional. Set it when the pool name does not reveal its
	// type, for example an NFS share named after a cluster. configureCPI uses
	// it to derive storage_backend and disk_format; when empty, both fall back
	// to a heuristic over the pool name.
	DiskStorageType string `json:"disk_storage_type" mapstructure:"disk_storage_type" yaml:"disk_storage_type,omitempty"`
	// StemcellStorage is the PVE storage pool that holds stemcell templates.
	// PVE-specific. Maps to pve.stemcell_storage in the bosh-proxmox-cpi-release
	// job properties. The CPI creates root disks as linked clones of the
	// template, which only works when the template and the root disk live on
	// the same pool, so this should match VMStorage. When empty, configureCPI
	// falls back to VMStorage, then to Artifacts.Data.StoragePool, then to
	// the hardcoded default "local".
	// Example: "data" (lvmthin pool), "local-lvm" (default thin LVM).
	StemcellStorage string `json:"stemcell_storage" mapstructure:"stemcell_storage" yaml:"stemcell_storage,omitempty"`
	// TemplateBridge is the PVE bridge attached to template VMs during the
	// auto-provision seed phase, which needs internet egress for
	// apt/cloud-init (DHCP by default, or a static address via the
	// TemplateSeed* fields below when the bridge has no DHCP). PVE-specific.
	// Defaults to "vmbr1"; hosts without a vmbr1 WAN bridge (e.g. nested
	// labs) set this to their SDN vnet bridge.
	TemplateBridge string `json:"template_bridge" mapstructure:"template_bridge" yaml:"template_bridge,omitempty"`
	// TemplateSeedIP, TemplateSeedGateway, TemplateSeedDNS, and
	// TemplateSeedSearchDomain give the template seed VM a static network
	// identity, used only when the TemplateBridge network has no DHCP.
	// Empty TemplateSeedIP means DHCP, today's default behavior.
	TemplateSeedIP           string        `json:"template_seed_ip"           mapstructure:"template_seed_ip"           yaml:"template_seed_ip,omitempty"`
	TemplateSeedGateway      string        `json:"template_seed_gateway"      mapstructure:"template_seed_gateway"      yaml:"template_seed_gateway,omitempty"`
	TemplateSeedDNS          []string      `json:"template_seed_dns"          mapstructure:"template_seed_dns"          yaml:"template_seed_dns,omitempty"`
	TemplateSeedSearchDomain string        `json:"template_seed_searchdomain" mapstructure:"template_seed_searchdomain" yaml:"template_seed_searchdomain,omitempty"`
	AccessKeyID              string        `json:"access_key_id"              mapstructure:"access_key_id"              yaml:"access_key_id,omitempty"`
	SecretAccessKey          string        `json:"secret_access_key"          mapstructure:"secret_access_key"          yaml:"secret_access_key,omitempty"`
	SubscriptionID           string        `json:"subscription_id"            mapstructure:"subscription_id"            yaml:"subscription_id,omitempty"`
	TenantID                 string        `json:"tenant_id"                  mapstructure:"tenant_id"                  yaml:"tenant_id,omitempty"`
	ClientID                 string        `json:"client_id"                  mapstructure:"client_id"                  yaml:"client_id,omitempty"`
	ClientSecret             string        `json:"client_secret"              mapstructure:"client_secret"              yaml:"client_secret,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	AuthURL                  string        `json:"auth_url"                   mapstructure:"auth_url"                   yaml:"auth_url,omitempty"`
	Username                 string        `json:"username"                   mapstructure:"username"                   yaml:"username,omitempty"`
	Password                 string        `json:"password"                   mapstructure:"password"                   yaml:"password,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	ProjectName              string        `json:"project_name"               mapstructure:"project_name"               yaml:"project_name,omitempty"`
	DomainName               string        `json:"domain_name"                mapstructure:"domain_name"                yaml:"domain_name,omitempty"`
	SessionToken             string        `json:"session_token"              mapstructure:"session_token"              yaml:"session_token,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
	BastionIP                string        `json:"bastion_ip"                 mapstructure:"bastion_ip"                 yaml:"bastion_ip,omitempty"`
	VPCCIDRBlock             string        `json:"vpc_cidr_block"             mapstructure:"vpc_cidr_block"             yaml:"vpc_cidr_block,omitempty"` // AWS-specific network CIDR
	Network                  NetworkConfig `json:"network"                    mapstructure:"network"                    yaml:"network,omitempty"`
	// NetworkCatalog is this bloc's resolved netlayout strategy catalog
	// (built-ins plus any Network.StrategyPaths definitions), built by
	// LoadWithParams. Never serialized; nil until LoadWithParams runs, in
	// which case ResolveReservedIPLayout falls back to netlayout.Builtins().
	NetworkCatalog   *netlayout.Catalog          `json:"-"                   mapstructure:"-"                   yaml:"-"`
	Bastion          Bastion                     `json:"bastion"             mapstructure:"bastion"             yaml:"bastion,omitempty"`
	Artifacts        ArtifactsConfig             `json:"artifacts"           mapstructure:"artifacts"           yaml:"artifacts,omitempty"`
	Jumpbox          Jumpbox                     `json:"jumpbox"             mapstructure:"jumpbox"             yaml:"jumpbox,omitempty"`
	Genesis          Genesis                     `json:"genesis"             mapstructure:"genesis"             yaml:"genesis,omitempty"`
	DeploymentsData  map[string]interface{}      `json:"deployments"         mapstructure:"deployments"         yaml:"deployments,omitempty"`
	Deployments      *DeploymentSettings         `json:"-"                   mapstructure:"-"                   yaml:"-"`
	DNS              []string                    `json:"dns"                 mapstructure:"dns"                 yaml:"dns,omitempty"`
	AZs              map[string]AvailabilityZone `json:"azs"                 mapstructure:"azs"                 yaml:"azs,omitempty"`
	SSHKeyStorageDir string                      `json:"ssh_key_storage_dir" mapstructure:"ssh_key_storage_dir" yaml:"ssh_key_storage_dir,omitempty"`
	// VaultInceptionPort pins the workstation-local inception vault listener
	// port for this bloc. Leave unset to use the port derived from the bloc
	// name (see InceptionVaultPort); set it only when a derived port clashes
	// with another service on the workstation.
	VaultInceptionPort int             `json:"vault_inception_port" mapstructure:"vault_inception_port" yaml:"vault_inception_port,omitempty"`
	Routers            ComponentConfig `json:"routers"              mapstructure:"routers"              yaml:"routers,omitempty"`
	Cells              ComponentConfig `json:"cells"                mapstructure:"cells"                yaml:"cells,omitempty"`
	// Additional fields from the example config
	FQDNs             *FQDNConfig          `json:"fqdns"               mapstructure:"fqdns"               yaml:"fqdns,omitempty"`
	S3                map[string]string    `json:"s3"                  mapstructure:"s3"                  yaml:"s3,omitempty"`
	AllowedIngressIPs []string             `json:"allowed_ingress_ips" mapstructure:"allowed_ingress_ips" yaml:"allowed_ingress_ips,omitempty"`
	Type              string               `json:"type"                mapstructure:"type"                yaml:"type,omitempty"`
	Environment       string               `json:"environment"         mapstructure:"environment"         yaml:"environment,omitempty"`
	Subnets           []Subnet             `json:"subnets"             mapstructure:"subnets"             yaml:"subnets,omitempty"`
	LBs               map[string]LBService `json:"lbs"                 mapstructure:"lbs"                 yaml:"lbs,omitempty"`
	// Users is not used, like Jumpbox.Users.
	Users map[string]string `json:"users" mapstructure:"users" yaml:"users,omitempty"`
	// Public IP configurations
	RouterPublicIPs    int `json:"router_public_ips"     mapstructure:"router_public_ips"     yaml:"router_public_ips,omitempty"`
	CFSSHPublicIPs     int `json:"cf_ssh_public_ips"     mapstructure:"cf_ssh_public_ips"     yaml:"cf_ssh_public_ips,omitempty"`
	JumpboxPublicIPs   int `json:"jumpbox_public_ips"    mapstructure:"jumpbox_public_ips"    yaml:"jumpbox_public_ips,omitempty"`
	TCPRouterPublicIPs int `json:"tcp_router_public_ips" mapstructure:"tcp_router_public_ips" yaml:"tcp_router_public_ips,omitempty"`

	// Structured public IPs configuration
	PublicIPs PublicIPsConfig `json:"public_ips" mapstructure:"public_ips" yaml:"public_ips,omitempty"`

	// AWS CPI defaults
	DefaultInstanceType string `json:"default_instance_type" mapstructure:"default_instance_type" yaml:"default_instance_type,omitempty"`
	DefaultDiskType     string `json:"default_disk_type"     mapstructure:"default_disk_type"     yaml:"default_disk_type,omitempty"`

	// Buckets configuration
	Buckets []BucketConfig `json:"buckets" mapstructure:"buckets" yaml:"buckets,omitempty"`

	// Blobstore policies (optional, for object storage buckets)
	Blobstore BlobstoreConfig `json:"blobstore" mapstructure:"blobstore" yaml:"blobstore,omitempty"`

	// SSH Keys storage for portability (bloc-name -> ed25519 private key)
	Keys map[string]string `json:"keys" mapstructure:"keys" yaml:"keys,omitempty"`

	// Tailscale carries per-bloc tailscale configuration. Per-bloc values
	// take precedence over the global ConfigFile.Tailscale defaults via
	// mergeTailscaleDefaults at load time.
	Tailscale *TailscaleConfig `json:"tailscale,omitempty" mapstructure:"tailscale" yaml:"tailscale,omitempty"`

	// Cloudflare carries per-bloc Cloudflare Tunnel configuration. Per-bloc
	// values take precedence over the global ConfigFile.Cloudflare defaults
	// via mergeCloudflareDefaults at load time.
	Cloudflare *CloudflareConfig `json:"cloudflare,omitempty" mapstructure:"cloudflare" yaml:"cloudflare,omitempty"`

	// ACME says that the bloc's managed services get publicly trusted
	// certificates through the DNS challenge in the Cloudflare zone, and
	// whether the operator accepts the ACME directory's terms. It holds no
	// zone id, because populate resolves the id from cloudflare.zone.
	ACME *ACMEConfig `json:"acme,omitempty" mapstructure:"acme" yaml:"acme,omitempty"`

	// Teardown names what the bastion's teardown verbs leave alone, such
	// as a deployment the bloc keeps on one of its directors.
	Teardown *TeardownConfig `json:"teardown,omitempty" mapstructure:"teardown" yaml:"teardown,omitempty"`

	// Shield shapes the SHIELD that the mgmt tier's services deploy, such
	// as the deployments its agent runtime config keeps the agent off.
	Shield *ShieldConfig `json:"shield,omitempty" mapstructure:"shield" yaml:"shield,omitempty"`

	// Ingress selects which provider fronts the bloc (cloudflared tunnel or
	// tailscale + DNS + bastion DNAT). Per-bloc values take precedence over
	// the global ConfigFile.Ingress defaults via mergeIngressDefaults.
	Ingress *IngressConfig `json:"ingress,omitempty" mapstructure:"ingress" yaml:"ingress,omitempty"`

	// CFCloudConfigCIDR is the subnet CIDR written into the CF cloud-config
	// network section. It must match the BOSH director network CIDR
	// (Network.CIDR) to avoid the Tailscale LAN route hazard. PVE-specific.
	// When empty, network pairing validation is skipped.
	CFCloudConfigCIDR string `json:"cf_cloud_config_cidr,omitempty" mapstructure:"cf_cloud_config_cidr" yaml:"cf_cloud_config_cidr,omitempty"`

	// EgressRanges lists the CIDRs that the bloc's traffic leaves from, as
	// the public internet sees them. The DNS challenge token's client IP
	// filter is pinned to these ranges. When the list is present, ocfp uses
	// it and makes no network call, which is how an air-gapped site sets
	// it. When it is absent, the populate step on the bastion reads its own
	// egress address from Cloudflare's trace endpoint and pins the filter to
	// that one address. Every entry must be a CIDR such as 203.0.113.7/32,
	// and a range that matches every address is refused.
	EgressRanges []string `json:"egress_ranges,omitempty" mapstructure:"egress_ranges" yaml:"egress_ranges,omitempty"`

	// VmidRangeStart is the lower bound (inclusive) of the PVE VMID range the
	// BOSH CPI may allocate. PVE-specific. When zero (unset), configureCPI uses
	// the default value 100, which clears PVE's own internal IDs (1-99).
	// Maps to vmid_range_start in the bosh-proxmox-cpi-release job properties.
	//
	// Note that this value reaches Vault but not the director. The BOSH kit
	// writes vmid_range_start as a literal 200 into the CPI properties and
	// deliberately does not source it from Vault, because safe stores every
	// leaf as a string and the CPI's config decoder rejects a string where it
	// wants an int. Overriding the director's floor means going through the
	// bosh-configs path (cpi.pve_vmid_range_start), not through this field.
	VmidRangeStart int `json:"vmid_range_start,omitempty" mapstructure:"vmid_range_start" yaml:"vmid_range_start,omitempty"`

	// VmidRangeEnd is the upper bound (inclusive) of the PVE VMID range the
	// BOSH CPI may allocate. PVE-specific. When zero (unset), configureCPI uses
	// the default value 5999. Must be greater than VmidRangeStart when both are
	// non-zero. Maps to vmid_range_end in the bosh-proxmox-cpi-release job properties.
	VmidRangeEnd int `json:"vmid_range_end,omitempty" mapstructure:"vmid_range_end" yaml:"vmid_range_end,omitempty"`

	// CfMaxInFlight is the maximum number of concurrent create_vm calls the
	// BOSH director issues per instance group during a CF deploy. PVE-specific.
	// Maps to cf_max_in_flight in the cloud-config update block and the
	// ops-serialize-deploy.yml ops file. Resolution order (Decision D1):
	//   1. This field when > 0 (explicit operator override).
	//   2. Live PVE node CPU count clamped to [4, 16] (requires API connectivity).
	//   3. Default 12 (sized to PVE's default storage worker thread count).
	// Set to 0 (or omit) to let the CLI derive the value automatically.
	CfMaxInFlight int `json:"cf_max_in_flight,omitempty" mapstructure:"cf_max_in_flight" yaml:"cf_max_in_flight,omitempty"`

	// SecretsBackend selects the genesis secrets deployment: "openbao" (default)
	// or "vault" (opt-in). Empty string resolves to "openbao". The inception
	// bootstrap vault is unaffected and always uses HCV.
	SecretsBackend string `json:"secrets_backend,omitempty" mapstructure:"secrets_backend" yaml:"secrets_backend,omitempty"`

	// SourcePath is the config file this bloc was loaded from, which the
	// worker enrollment reads to find the workstation's other blocs.
	// Never serialized; empty for a config that no file loaded.
	SourcePath string `json:"-" mapstructure:"-" yaml:"-"`
}

// SecretsBackendName returns the resolved secrets backend name.
// Empty string and "openbao" both resolve to "openbao" (the default).
// Only an explicit "vault" value returns "vault".
func (c *Config) SecretsBackendName() string {
	if c.SecretsBackend == "vault" {
		return "vault"
	}

	return "openbao"
}

// BlobstoreMode constants for PVE bloc-scoped blobstore configuration.
const (
	// BlobstoreModeLocal indicates no external object storage; bucket creation is skipped.
	BlobstoreModeLocal = "local"
	// BlobstoreModeExternal indicates an S3-compatible blobstore (Ceph RGW, RustFS, etc.).
	BlobstoreModeExternal = "external"
	// BlobstoreDefaultRegion is the default S3 region used when none is configured.
	BlobstoreDefaultRegion = "us-east-1"
)

// ErrBlobstoreEndpointRequired is returned when mode=external without an endpoint.
var ErrBlobstoreEndpointRequired = errors.New("blobstore.endpoint is required when mode is external")

// ErrBlobstoreCredentialsRequired is returned when mode=external without credentials.
var ErrBlobstoreCredentialsRequired = errors.New("blobstore.access_key and blobstore.secret_key are required when mode is external")

// ErrBlobstoreInvalidMode is returned for an unrecognized blobstore mode value.
var ErrBlobstoreInvalidMode = errors.New("blobstore.mode must be 'local' or 'external'")

// BlobstoreConfig controls versioning/lifecycle policies for expected buckets
// AND provides bloc-scoped blobstore mode/endpoint/credentials for providers
// (PVE) that lack a native object-storage layer.
//
// Mode defaults to "local". External mode points at any S3-compatible service
// (Ceph RGW, RustFS, etc.) and requires endpoint + access_key + secret_key.
type BlobstoreConfig struct {
	EnablePolicies bool `json:"enablePolicies,omitempty" mapstructure:"enablePolicies" yaml:"enablePolicies,omitempty"`

	// Per-bucket overrides
	BoshBlobstore BucketSettings `json:"boshBlobstore,omitempty" mapstructure:"boshBlobstore" yaml:"boshBlobstore,omitempty"`
	CFBuildpacks  BucketSettings `json:"cfBuildpacks,omitempty"  mapstructure:"cfBuildpacks"  yaml:"cfBuildpacks,omitempty"`
	CFDroplets    BucketSettings `json:"cfDroplets,omitempty"    mapstructure:"cfDroplets"    yaml:"cfDroplets,omitempty"`
	CFAppPackages BucketSettings `json:"cfAppPackages,omitempty" mapstructure:"cfAppPackages" yaml:"cfAppPackages,omitempty"`

	// Bloc-scoped S3-compatible blobstore configuration (used primarily by
	// the PVE provider, which has no native object store).
	Mode      string `json:"mode,omitempty"       mapstructure:"mode"       yaml:"mode,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"   mapstructure:"endpoint"   yaml:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"     mapstructure:"region"     yaml:"region,omitempty"`
	AccessKey string `json:"access_key,omitempty" mapstructure:"access_key" yaml:"access_key,omitempty"`
	SecretKey string `json:"secret_key,omitempty" mapstructure:"secret_key" yaml:"secret_key,omitempty"` // #nosec -- field name is descriptive
	CACert    string `json:"ca_cert,omitempty"    mapstructure:"ca_cert"    yaml:"ca_cert,omitempty"`
	PathStyle *bool  `json:"path_style,omitempty" mapstructure:"path_style" yaml:"path_style,omitempty"`
}

// UnmarshalYAML accepts both camelCase and snake_case keys for the new bloc-
// scoped blobstore fields, while preserving the existing camelCase policy
// fields. Aliases handled: access_key/accessKey, secret_key/secretKey,
// path_style/pathStyle, ca_cert/caCert.
//
// Validation is intentionally NOT performed here; callers run Validate after
// load so the error path matches the rest of the config package.
func (b *BlobstoreConfig) UnmarshalYAML(data []byte) error {
	type rawBlobstore struct {
		EnablePolicies bool           `yaml:"enablePolicies,omitempty"`
		BoshBlobstore  BucketSettings `yaml:"boshBlobstore,omitempty"`
		CFBuildpacks   BucketSettings `yaml:"cfBuildpacks,omitempty"`
		CFDroplets     BucketSettings `yaml:"cfDroplets,omitempty"`
		CFAppPackages  BucketSettings `yaml:"cfAppPackages,omitempty"`

		Mode        string `yaml:"mode,omitempty"`
		Endpoint    string `yaml:"endpoint,omitempty"`
		Region      string `yaml:"region,omitempty"`
		AccessKey   string `yaml:"access_key,omitempty"`
		AccessKeyCC string `yaml:"accessKey,omitempty"`
		SecretKey   string `yaml:"secret_key,omitempty"`
		SecretKeyCC string `yaml:"secretKey,omitempty"`
		CACert      string `yaml:"ca_cert,omitempty"`
		CACertCC    string `yaml:"caCert,omitempty"`
		PathStyle   *bool  `yaml:"path_style,omitempty"`
		PathStyleCC *bool  `yaml:"pathStyle,omitempty"`
	}

	var raw rawBlobstore

	err := yaml.Unmarshal(data, &raw)
	if err != nil {
		return yaml.In("blobstore config", err)
	}

	b.EnablePolicies = raw.EnablePolicies
	b.BoshBlobstore = raw.BoshBlobstore
	b.CFBuildpacks = raw.CFBuildpacks
	b.CFDroplets = raw.CFDroplets
	b.CFAppPackages = raw.CFAppPackages

	b.Mode = strings.ToLower(strings.TrimSpace(raw.Mode))
	b.Endpoint = raw.Endpoint
	b.Region = raw.Region
	b.AccessKey = firstSetString(raw.AccessKey, raw.AccessKeyCC)
	b.SecretKey = firstSetString(raw.SecretKey, raw.SecretKeyCC)
	b.CACert = firstSetString(raw.CACert, raw.CACertCC)

	switch {
	case raw.PathStyle != nil:
		b.PathStyle = raw.PathStyle
	case raw.PathStyleCC != nil:
		b.PathStyle = raw.PathStyleCC
	}

	return nil
}

// ResolvedMode returns the effective blobstore mode, defaulting to local when
// unset.
func (b *BlobstoreConfig) ResolvedMode() string {
	if b == nil {
		return BlobstoreModeLocal
	}

	mode := strings.ToLower(strings.TrimSpace(b.Mode))
	if mode == "" {
		return BlobstoreModeLocal
	}

	return mode
}

// ResolvedPathStyle returns the effective path_style setting, defaulting to
// true (Ceph/RustFS friendly) when not configured.
func (b *BlobstoreConfig) ResolvedPathStyle() bool {
	if b == nil || b.PathStyle == nil {
		return true
	}

	return *b.PathStyle
}

// ResolvedRegion returns the configured region or the default region when
// unset.
func (b *BlobstoreConfig) ResolvedRegion() string {
	if b == nil || strings.TrimSpace(b.Region) == "" {
		return BlobstoreDefaultRegion
	}

	return b.Region
}

// Validate ensures external mode has required fields.
func (b *BlobstoreConfig) Validate() error {
	if b == nil {
		return nil
	}

	mode := b.ResolvedMode()
	switch mode {
	case BlobstoreModeLocal, "":
		return nil
	case BlobstoreModeExternal:
		if strings.TrimSpace(b.Endpoint) == "" {
			return ErrBlobstoreEndpointRequired
		}

		if strings.TrimSpace(b.AccessKey) == "" || strings.TrimSpace(b.SecretKey) == "" {
			return ErrBlobstoreCredentialsRequired
		}

		return nil
	default:
		return fmt.Errorf("%w: %q", ErrBlobstoreInvalidMode, b.Mode)
	}
}

// Common default network CIDR for several providers.
const (
	defaultNetworkCIDR = "10.0.0.0/16"
	configFileMode     = 0o600

	// Network CIDR splitting constants.
	subnetSplitCount    = 4  // Number of subnets to carve from a /20 network
	subnetReservedCount = 3  // Number of usable subnets (skip first reserved)
	cidrPartCount       = 2  // Expected parts when splitting CIDR by "/"
	ipOctetCount        = 4  // Number of octets in an IPv4 address
	maxPrefixLen        = 32 // Maximum IPv4 prefix length
	octetBitmask        = 0xFF
	octetShift24        = 24
	octetShift16        = 16
	octetShift8         = 8

	// providerStackIT is the canonical lower-case provider name for STACKIT.
	providerStackIT = "stackit"
	// dnsCloudflare is Cloudflare's primary resolver, used as the default DNS.
	dnsCloudflare = "1.1.1.1"
)

// BucketSettings specify data-plane policies.
type BucketSettings struct {
	Versioning     bool `json:"versioning,omitempty"     mapstructure:"versioning"     yaml:"versioning,omitempty"`
	NoncurrentDays int  `json:"noncurrentDays,omitempty" mapstructure:"noncurrentDays" yaml:"noncurrentDays,omitempty"`
}

// NetworkConfig represents network configuration.
type NetworkConfig struct {
	CloudEgress    string   `json:"cloudEgress,omitempty"    mapstructure:"cloudEgress"    yaml:"cloudEgress,omitempty"`
	ID             string   `json:"id,omitempty"             mapstructure:"id"             yaml:"id,omitempty"`
	Name           string   `json:"name,omitempty"           mapstructure:"name"           yaml:"name,omitempty"`
	CIDR           string   `json:"cidr,omitempty"           mapstructure:"cidr"           yaml:"cidr,omitempty"`
	NetworkCIDR    string   `json:"networkCidr,omitempty"    mapstructure:"networkCidr"    yaml:"networkCidr,omitempty"`
	SubnetID       string   `json:"subnetId,omitempty"       mapstructure:"subnetId"       yaml:"subnetId,omitempty"`
	DNS            []string `json:"dns,omitempty"            mapstructure:"dns"            yaml:"dns,omitempty"`
	DNSServers     []string `json:"dnsServers,omitempty"     mapstructure:"dnsServers"     yaml:"dnsServers,omitempty"`
	SubnetStrategy string   `json:"subnetStrategy,omitempty" mapstructure:"subnetStrategy" yaml:"subnetStrategy,omitempty"`
	Subnets        []Subnet `json:"subnets,omitempty"        mapstructure:"subnets"        yaml:"subnets,omitempty"`

	// SubnetRecords selects how the PVE vault populate writes each subnet
	// record's cidr, cidr_block and gateway. SubnetRecordsParent (the empty
	// default) stamps the parent network CIDR and gateway on every record,
	// for blocs whose subnets are carves of one flat network with one
	// gateway. SubnetRecordsPerSubnet writes each subnet's own child CIDR
	// and the child's base+1 gateway, for blocs where every subnet routes
	// through its own gateway. PVE-specific; validated by
	// ValidateSubnetRecords.
	SubnetRecords string `json:"subnetRecords,omitempty" mapstructure:"subnetRecords" yaml:"subnetRecords,omitempty"`

	// AvailableIPStart / AvailableIPEnd bound the per-subnet available allocation
	// band written to vault as available_0/available_1 reserved-ips keys. Genesis'
	// cloud-config IPAM (_get_subnet_ranges) reads these to confine kit-generated
	// networks (CF, etc.) to a range that clears the infra IPs the CLI/bootstrap
	// place. Empty => derived defaults (gateway+19 .. gateway+249).
	AvailableIPStart string `json:"availableIpStart,omitempty" mapstructure:"availableIpStart" yaml:"availableIpStart,omitempty"`
	AvailableIPEnd   string `json:"availableIpEnd,omitempty"   mapstructure:"availableIpEnd"   yaml:"availableIpEnd,omitempty"`

	// Strategy selects the reserved-IP layout strategy (see internal/netlayout)
	// used to number infra/mgmt/ocf tier addresses within this bloc's subnets.
	// Empty resolves to the provider/subnetStrategy default (see
	// netlayout.DefaultNameFor). Validated against the bloc's catalog (see
	// StrategyPaths and Config.NetworkCatalog) by
	// (*Config).ResolveReservedIPLayout, called from LoadWithParams, with an
	// error wrapping netlayout.ErrUnknownStrategy for an unrecognized name —
	// not at UnmarshalYAML time, since a BYO strategy name is not knowable
	// until network.strategyPaths has been loaded.
	Strategy string `json:"strategy,omitempty" mapstructure:"strategy" yaml:"strategy,omitempty"`

	// StrategyPaths names operator-supplied BYO strategy definition files or
	// directories (see internal/netlayout's Definition YAML shape), loaded
	// alongside the built-in strategies into this bloc's catalog by
	// LoadWithParams. A relative entry resolves against the directory
	// containing the config file itself. Empty means "built-ins only".
	StrategyPaths []string `json:"strategyPaths,omitempty" mapstructure:"strategyPaths" yaml:"strategyPaths,omitempty"`

	// Bands carries per-tier reserved-IP band overrides for the selected
	// Strategy. Zero-value Band entries mean "no override, use the strategy's
	// default layout for that tier" — offsets are relative to a subnet's
	// base address, and each tier is named explicitly rather than assuming
	// a single implicit tier.
	Bands NetworkBands `json:"bands,omitempty" mapstructure:"bands" yaml:"bands,omitempty"`

	// Statics carries per-tier overrides that move one of the selected
	// Strategy's named statics to another offset, relative to each
	// workload subnet's base address. An empty override means the static
	// stays where the strategy puts it. Validated against the strategy and
	// the subnet when reserved IPs are computed (see ApplyStaticOverrides).
	Statics NetworkStatics `json:"statics,omitempty" mapstructure:"statics" yaml:"statics,omitempty"`
}

// Band is a start/end offset pair for a reserved-IP band override, relative
// to a subnet's base address. Zero value means unset.
type Band struct {
	Start int `json:"start,omitempty" mapstructure:"start" yaml:"start,omitempty"`
	End   int `json:"end,omitempty"   mapstructure:"end"   yaml:"end,omitempty"`
}

// NetworkBands groups per-tier reserved-IP band overrides addressed by
// netlayout.Tier name. Only Infra and Mgmt are exposed today; an Ocf band is
// deliberately not shipped by this field yet.
type NetworkBands struct {
	Infra Band `json:"infra,omitempty" mapstructure:"infra" yaml:"infra,omitempty"`
	Mgmt  Band `json:"mgmt,omitempty"  mapstructure:"mgmt"  yaml:"mgmt,omitempty"`
}

// normalizeDNS converges the resolver list onto both DNS and DNSServers so
// that consumers reading either field see the same servers. The YAML keys
// dnsServers and dns_servers both land in DNSServers and win over dns; when
// only dns is set it is mirrored into DNSServers. Called from UnmarshalYAML
// and again from applyDefaults so a Config assembled without YAML (tests,
// programmatic callers) converges on the same load path.
func (n *NetworkConfig) normalizeDNS() {
	switch {
	case len(n.DNSServers) > 0:
		n.DNS = slices.Clone(n.DNSServers)
	case len(n.DNS) > 0:
		n.DNSServers = slices.Clone(n.DNS)
	}
}

// UnmarshalYAML accepts the historical snake_case key network_cidr alongside
// the documented cidr / networkCidr forms. goccy/go-yaml matches struct tags
// case-sensitively, so without this hook a config that writes network_cidr
// silently falls back to the package default and the bastion lands on the
// wrong subnet — a trap that has bitten PVE bridge-mode deployments.
//
// Precedence when more than one key is set: cidr > networkCidr > network_cidr.
// NetworkCIDR is populated for downstream consumers that look only at that
// field.
func (n *NetworkConfig) UnmarshalYAML(data []byte) error {
	type rawNetwork struct {
		CloudEgress    string   `yaml:"cloudEgress,omitempty"`
		ID             string   `yaml:"id,omitempty"`
		Name           string   `yaml:"name,omitempty"`
		CIDR           string   `yaml:"cidr,omitempty"`
		NetworkCIDR    string   `yaml:"networkCidr,omitempty"`
		NetworkCIDRSC  string   `yaml:"network_cidr,omitempty"`
		SubnetID       string   `yaml:"subnetId,omitempty"`
		SubnetIDSC     string   `yaml:"subnet_id,omitempty"`
		DNS            []string `yaml:"dns,omitempty"`
		DNSServers     []string `yaml:"dnsServers,omitempty"`
		DNSServersSC   []string `yaml:"dns_servers,omitempty"`
		SubnetStrategy string   `yaml:"subnetStrategy,omitempty"`
		Subnets        []Subnet `yaml:"subnets,omitempty"`

		SubnetRecords   string `yaml:"subnetRecords,omitempty"`
		SubnetRecordsSC string `yaml:"subnet_records,omitempty"`

		AvailableIPStart   string `yaml:"availableIpStart,omitempty"`
		AvailableIPStartSC string `yaml:"available_ip_start,omitempty"`
		AvailableIPEnd     string `yaml:"availableIpEnd,omitempty"`
		AvailableIPEndSC   string `yaml:"available_ip_end,omitempty"`

		// LegacyBandStart/End and their snake_case aliases mirror the removed
		// single-band keys. They are decoded only so UnmarshalYAML can detect
		// their presence and fail loudly with ErrAvailableBandRemoved instead
		// of silently ignoring them.
		LegacyBandStart   int `yaml:"availableBandStart,omitempty"`
		LegacyBandStartSC int `yaml:"available_band_start,omitempty"`
		LegacyBandEnd     int `yaml:"availableBandEnd,omitempty"`
		LegacyBandEndSC   int `yaml:"available_band_end,omitempty"`

		Strategy        string         `yaml:"strategy,omitempty"`
		StrategySC      string         `yaml:"network_strategy,omitempty"`
		StrategyPaths   []string       `yaml:"strategyPaths,omitempty"`
		StrategyPathsSC []string       `yaml:"strategy_paths,omitempty"`
		Bands           NetworkBands   `yaml:"bands,omitempty"`
		Statics         NetworkStatics `yaml:"statics,omitempty"`
	}

	var raw rawNetwork

	err := yaml.Unmarshal(data, &raw)
	if err != nil {
		return yaml.In("network config", err)
	}

	n.CloudEgress = raw.CloudEgress
	n.ID = raw.ID
	n.Name = raw.Name
	n.CIDR = firstSetString(raw.CIDR, raw.NetworkCIDR, raw.NetworkCIDRSC)
	n.NetworkCIDR = firstSetString(raw.NetworkCIDR, raw.NetworkCIDRSC, raw.CIDR)
	n.SubnetID = firstSetString(raw.SubnetID, raw.SubnetIDSC)
	n.DNS = raw.DNS

	if len(raw.DNSServers) > 0 {
		n.DNSServers = raw.DNSServers
	} else {
		n.DNSServers = raw.DNSServersSC
	}

	n.normalizeDNS()

	n.SubnetStrategy = raw.SubnetStrategy
	n.Subnets = raw.Subnets
	n.SubnetRecords = firstSetString(raw.SubnetRecords, raw.SubnetRecordsSC)
	n.AvailableIPStart = firstSetString(raw.AvailableIPStart, raw.AvailableIPStartSC)
	n.AvailableIPEnd = firstSetString(raw.AvailableIPEnd, raw.AvailableIPEndSC)

	if raw.LegacyBandStart != 0 || raw.LegacyBandStartSC != 0 ||
		raw.LegacyBandEnd != 0 || raw.LegacyBandEndSC != 0 {
		return ErrAvailableBandRemoved
	}

	// Strategy-name validation is deferred to LoadWithParams (via
	// (*Config).ResolveReservedIPLayout): a BYO strategy name is not
	// resolvable here, before network.strategyPaths has been loaded into a
	// catalog.
	n.Strategy = firstSetString(raw.Strategy, raw.StrategySC)

	if len(raw.StrategyPaths) > 0 {
		n.StrategyPaths = raw.StrategyPaths
	} else {
		n.StrategyPaths = raw.StrategyPathsSC
	}

	n.Bands = raw.Bands
	n.Statics = raw.Statics

	return nil
}

// Allowed values for network.subnet_records.
const (
	// SubnetRecordsParent writes the parent network CIDR and gateway on every
	// subnet record. It is the behavior when the key is empty.
	SubnetRecordsParent = "parent"
	// SubnetRecordsPerSubnet writes each subnet's own CIDR and base+1 gateway.
	SubnetRecordsPerSubnet = "per_subnet"
)

// ValidateSubnetRecords reports whether value is an accepted
// network.subnet_records setting: empty (meaning parent), "parent", or
// "per_subnet".
func ValidateSubnetRecords(value string) error {
	switch value {
	case "", SubnetRecordsParent, SubnetRecordsPerSubnet:
		return nil
	default:
		return ErrSubnetRecordsInvalid(value)
	}
}

func firstSetString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// ResolveReservedIPLayout resolves this bloc's reserved-IP layout: the
// explicit network.strategy when set, else the provider default
// (netlayout.DefaultNameFor), looked up in the bloc's catalog (built-ins
// plus any network.strategyPaths definitions). NetworkCatalog is nil for a
// *Config built by hand rather than LoadWithParams (most tests), in which
// case this falls back to netlayout.Builtins() so BYO-name resolution is
// the only thing such a Config cannot do.
func (c *Config) ResolveReservedIPLayout() (netlayout.Layout, error) {
	catalog := c.NetworkCatalog
	if catalog == nil {
		catalog = netlayout.Builtins()
	}

	name := c.Network.Strategy
	if name == "" {
		name = netlayout.DefaultNameFor(c.Provider, c.Network.SubnetStrategy)
	}

	return catalog.Lookup(name)
}

// mergePVEDefaults fills empty PVE credential fields on bloc from defaults.
// Bloc values take precedence; defaults supply values only when the bloc
// field is empty. Non-credential fields on bloc are never modified.
// No-ops when either argument is nil.
func mergePVEDefaults(bloc *Config, defaults *PVEDefaults) {
	if bloc == nil || defaults == nil {
		return
	}

	bloc.AuthToken = firstSetString(bloc.AuthToken, defaults.AuthToken)
	bloc.TokenSecret = firstSetString(bloc.TokenSecret, defaults.TokenSecret)
	bloc.Username = firstSetString(bloc.Username, defaults.Username)
	bloc.Password = firstSetString(bloc.Password, defaults.Password)
}

// Subnet configuration.
type Subnet struct {
	ID               string `json:"id,omitempty"               mapstructure:"id"               yaml:"id,omitempty"`
	Name             string `json:"name,omitempty"             mapstructure:"name"             yaml:"name,omitempty"`
	CIDR             string `json:"cidr,omitempty"             mapstructure:"cidr"             yaml:"cidr,omitempty"`
	AvailabilityZone string `json:"availabilityZone,omitempty" mapstructure:"availabilityZone" yaml:"availabilityZone,omitempty"`
	Type             string `json:"type,omitempty"             mapstructure:"type"             yaml:"type,omitempty"`
}

// Bastion configuration.
type Bastion struct {
	Flavor       string `json:"flavor,omitempty"           mapstructure:"flavor"           yaml:"flavor,omitempty"`
	InstanceType string `json:"instanceType,omitempty"     mapstructure:"instanceType"     yaml:"instanceType,omitempty"`
	Image        string `json:"image,omitempty"            mapstructure:"image"            yaml:"image,omitempty"`
	OS           string `json:"os,omitempty"               mapstructure:"os"               yaml:"os,omitempty"`
	OSVersion    string `json:"osVersion,omitempty"        mapstructure:"osVersion"        yaml:"osVersion,omitempty"`
	Keypair      string `json:"keypair,omitempty"          mapstructure:"keypair"          yaml:"keypair,omitempty"`
	SSHUser      string `json:"sshUser,omitempty"          mapstructure:"sshUser"          yaml:"sshUser,omitempty"`
	SSHOptions   string `json:"sshOptions,omitempty"       mapstructure:"sshOptions"       yaml:"sshOptions,omitempty"`
	SSHKeyDir    string `json:"sshKeyStorageDir,omitempty" mapstructure:"sshKeyStorageDir" yaml:"sshKeyStorageDir,omitempty"`
	SSHKeyName   string `json:"sshKeyName,omitempty"       mapstructure:"sshKeyName"       yaml:"sshKeyName,omitempty"`
	UserData     string `json:"userData,omitempty"         mapstructure:"userData"         yaml:"userData,omitempty"`
	RootDiskSize int    `json:"rootDiskSize,omitempty"     mapstructure:"rootDiskSize"     yaml:"rootDiskSize,omitempty"`
	// Data configures the persistent data disk that lets the bastion's
	// operating system be replaced without losing operator state.
	Data    BastionDataConfig `json:"data,omitempty"    mapstructure:"data"    yaml:"data,omitempty"`
	Genesis Genesis           `json:"genesis,omitempty" mapstructure:"genesis" yaml:"genesis,omitempty"`
	Git     GitConfig         `json:"git,omitempty"     mapstructure:"git"     yaml:"git,omitempty"`
	// OCFPCLI selects how the ocfp binary reaches the bastion. See OCFPCLIConfig.
	OCFPCLI OCFPCLIConfig `json:"ocfpCli,omitempty" mapstructure:"ocfpCli" yaml:"ocfpCli,omitempty"`
	// Worker holds the bloc worker's enrollment settings, which the
	// worker_service phase reads. See BastionWorkerConfig.
	Worker BastionWorkerConfig `json:"worker,omitempty" mapstructure:"worker" yaml:"worker,omitempty"`
	// Deploy names the bloc's Genesis environments that the bloc build
	// deploys on the bastion once the bastion is ready, one at a time and
	// in the order written here. Each entry is an environment's name, such
	// as "lab-mgmt", whose env file is in one of the bastion's deployment
	// repositories. An empty or absent list deploys nothing, and the bloc
	// build never deploys an environment this list doesn't name.
	Deploy []string `json:"deploy,omitempty" mapstructure:"deploy" yaml:"deploy,omitempty"`
	// Optional overrides for tooling installation/selection
	Tools     OverrideSets `json:"tools,omitempty"     mapstructure:"tools"     yaml:"tools,omitempty"`
	CFPlugins OverrideSets `json:"cfPlugins,omitempty" mapstructure:"cfPlugins" yaml:"cfPlugins,omitempty"`
	Snaps     OverrideSets `json:"snaps,omitempty"     mapstructure:"snaps"     yaml:"snaps,omitempty"`
	Brews     OverrideSets `json:"brews,omitempty"     mapstructure:"brews"     yaml:"brews,omitempty"`
	// Per-item override maps (by name)
	ToolOverrides     map[string]ToolOverride     `json:"toolOverrides,omitempty"     mapstructure:"toolOverrides"     yaml:"toolOverrides,omitempty"`
	CFPluginOverrides map[string]CFPluginOverride `json:"cfPluginOverrides,omitempty" mapstructure:"cfPluginOverrides" yaml:"cfPluginOverrides,omitempty"`
	SnapOverrides     map[string]SnapOverride     `json:"snapOverrides,omitempty"     mapstructure:"snapOverrides"     yaml:"snapOverrides,omitempty"`
	BrewOverrides     map[string]BrewOverride     `json:"brewOverrides,omitempty"     mapstructure:"brewOverrides"     yaml:"brewOverrides,omitempty"`
	// SSH keys to add to the bastion's authorized_keys, keyed by a label.
	// Values: a direct public key, "github/<username>", "gitlab/<username>",
	// or the host forms "github.com/<username>" and "gitlab.com/<username>",
	// optionally with https:// in front and .keys at the end. See
	// ParseBastionKeySpec. An entry that does not parse is a warning at
	// config load and an error when ocfp init bastion applies the keys.
	Keys map[string]string `json:"keys,omitempty" mapstructure:"keys" yaml:"keys,omitempty"`
	// OnLinkRoutes lists destinations the bastion must reach on-link rather
	// than through its default gateway, as bare addresses or CIDRs. They are
	// written into the cloud-init network-config, so cloud-init's regeneration
	// on every boot preserves them and a reprovision does not lose them the
	// way a hand-edited netplan file does.
	//
	// Treat an entry here as debt, not configuration. It means the bastion's
	// subnet and that destination are asymmetrically routed, which on this
	// platform has meant a bastion attached to a bridge whose declared
	// gateway address exists on no interface. The failure it papers over is a
	// hang after a successful TCP handshake rather than a refusal, because
	// only the ACK is lost, so it reads as a slow host rather than a broken
	// route. Prefer fixing the attachment.
	OnLinkRoutes []string `json:"onLinkRoutes,omitempty" mapstructure:"onLinkRoutes" yaml:"onLinkRoutes,omitempty"`
	// GitHubSSHPort selects the port the bastion uses to reach GitHub over
	// SSH. Leave it unset or at 22 for a direct connection. Set it to 443 on
	// a site whose firewall inspects outbound port 22, where the TCP connect
	// succeeds but the SSH banner never arrives. With 443 the bastion ssh
	// config sends github.com traffic to ssh.github.com on port 443 and the
	// known_hosts scan is keyed the same way. Any other value fails
	// validation.
	GitHubSSHPort int `json:"githubSshPort,omitempty" mapstructure:"githubSshPort" yaml:"githubSshPort,omitempty"`
}

// UnmarshalYAML accepts snake_case aliases for Bastion's multi-word keys.
// goccy/go-yaml matches struct tags case-sensitively, so before this hook a
// config writing ssh_user bound nothing and the field fell through to its
// package default. Every bloc config in the fleet writes ssh_user, and the
// default happens to be the same value, which is why the gap stayed invisible:
// it would have surfaced only when somebody set a username that was not the
// default, and then as a login failure far from its cause.
//
// The primary decode runs against the struct's own tags, so fields not listed
// below keep binding as they always did. Only the aliases are enumerated here,
// and each one loses to an explicitly set camelCase key.
func (b *Bastion) UnmarshalYAML(data []byte) error {
	// A defined type does not inherit methods, so decoding through it avoids
	// re-entering this hook.
	type bastionFields Bastion

	var primary bastionFields

	if err := yaml.Unmarshal(data, &primary); err != nil {
		return yaml.In("bastion config", err)
	}

	*b = Bastion(primary)

	var aliases struct {
		InstanceType  string        `yaml:"instance_type,omitempty"`
		OCFPCLI       OCFPCLIConfig `yaml:"ocfp_cli,omitempty"`
		OSVersion     string        `yaml:"os_version,omitempty"`
		SSHUser       string        `yaml:"ssh_user,omitempty"`
		SSHOptions    string        `yaml:"ssh_options,omitempty"`
		SSHKeyDir     string        `yaml:"ssh_key_storage_dir,omitempty"`
		SSHKeyName    string        `yaml:"ssh_key_name,omitempty"`
		UserData      string        `yaml:"user_data,omitempty"`
		RootDiskSize  int           `yaml:"root_disk_size,omitempty"`
		GitHubSSHPort int           `yaml:"github_ssh_port,omitempty"`
		OnLinkRoutes  []string      `yaml:"on_link_routes,omitempty"`
	}

	if err := yaml.Unmarshal(data, &aliases); err != nil {
		return yaml.In("bastion config", err)
	}

	b.InstanceType = firstSetString(b.InstanceType, aliases.InstanceType)
	b.OCFPCLI.Source = firstSetString(b.OCFPCLI.Source, aliases.OCFPCLI.Source)
	b.OCFPCLI.Version = firstSetString(b.OCFPCLI.Version, aliases.OCFPCLI.Version)
	b.OCFPCLI.Trust = firstSetString(b.OCFPCLI.Trust, aliases.OCFPCLI.Trust)
	b.OSVersion = firstSetString(b.OSVersion, aliases.OSVersion)
	b.SSHUser = firstSetString(b.SSHUser, aliases.SSHUser)
	b.SSHOptions = firstSetString(b.SSHOptions, aliases.SSHOptions)
	b.SSHKeyDir = firstSetString(b.SSHKeyDir, aliases.SSHKeyDir)
	b.SSHKeyName = firstSetString(b.SSHKeyName, aliases.SSHKeyName)
	b.UserData = firstSetString(b.UserData, aliases.UserData)

	if b.RootDiskSize == 0 {
		b.RootDiskSize = aliases.RootDiskSize
	}

	if b.GitHubSSHPort == 0 {
		b.GitHubSSHPort = aliases.GitHubSSHPort
	}

	if len(b.OnLinkRoutes) == 0 {
		b.OnLinkRoutes = aliases.OnLinkRoutes
	}

	return nil
}

// GitHub SSH ports the bastion may be configured to use.
const (
	GitHubSSHPortDefault = 22
	GitHubSSHPortHTTPS   = 443
)

// Validate rejects a bastion config whose githubSshPort is neither the
// default nor 443. Zero means unset and behaves as 22. A keys entry that
// cannot be read is not an error here; see KeyWarnings.
func (b *Bastion) Validate() error {
	switch b.GitHubSSHPort {
	case 0, GitHubSSHPortDefault, GitHubSSHPortHTTPS:
		return nil
	default:
		return ErrBastionGitHubSSHPortInvalid(b.GitHubSSHPort)
	}
}

// EffectiveGitHubSSHPort returns the port the bastion should use for GitHub
// over SSH, mapping the unset zero value to 22.
func (b *Bastion) EffectiveGitHubSSHPort() int {
	if b.GitHubSSHPort == 0 {
		return GitHubSSHPortDefault
	}

	return b.GitHubSSHPort
}

// Jumpbox configuration for jumpbox user accounts.
type Jumpbox struct {
	// Users is read so that a config that still sets it loads, and nothing
	// uses it. See warnUnusedJumpboxUsers.
	Users map[string]string `json:"users,omitempty" mapstructure:"users" yaml:"users,omitempty"`
}

// ComponentConfig represents configuration for CF components.
type ComponentConfig struct {
	Flavor   string `json:"flavor,omitempty"   mapstructure:"flavor"   yaml:"flavor,omitempty"`
	Image    string `json:"image,omitempty"    mapstructure:"image"    yaml:"image,omitempty"`
	Count    int    `json:"count,omitempty"    mapstructure:"count"    yaml:"count,omitempty"`
	DiskSize int    `json:"diskSize,omitempty" mapstructure:"diskSize" yaml:"diskSize,omitempty"`
}

// Default Genesis source, used when neither genesis.repo nor
// bastion.genesis.repo is set. RubidiumStudios carries the maintained
// v3.2.x line. The genesis-community fork it grew out of reads the safe
// version from stderr only, so with safe 1.10 or newer every command there
// dies with "Missing safe".
const (
	DefaultGenesisRepo          = "git@github.com:RubidiumStudios/genesis"
	DefaultGenesisBranch        = "v3.2.x-dev"
	DefaultGenesisVersionPrefix = "3.2.0"
)

// Genesis configuration.
type Genesis struct {
	Enabled       bool   `json:"enabled,omitempty"       mapstructure:"enabled"       yaml:"enabled,omitempty"`
	Repo          string `json:"repo,omitempty"          mapstructure:"repo"          yaml:"repo,omitempty"`
	Branch        string `json:"branch,omitempty"        mapstructure:"branch"        yaml:"branch,omitempty"`
	Commit        string `json:"commit,omitempty"        mapstructure:"commit"        yaml:"commit,omitempty"`
	VersionPrefix string `json:"versionPrefix,omitempty" mapstructure:"versionPrefix" yaml:"versionPrefix,omitempty"`
}

// GitConfig represents Git configuration for the bastion.
type GitConfig struct {
	User GitUser `json:"user,omitempty" mapstructure:"user" yaml:"user,omitempty"`
}

// GitUser represents Git user configuration.
type GitUser struct {
	Name  string `json:"name,omitempty"  mapstructure:"name"  yaml:"name,omitempty"`
	Email string `json:"email,omitempty" mapstructure:"email" yaml:"email,omitempty"`
}

// OverrideSets allows enabling or disabling named items via config.
type OverrideSets struct {
	Enable  []string `json:"enable,omitempty"  mapstructure:"enable"  yaml:"enable,omitempty"`
	Disable []string `json:"disable,omitempty" mapstructure:"disable" yaml:"disable,omitempty"`
}

// OCFPCLIConfig selects how the ocfp binary is installed on the bastion.
//
// Source is "release" (the default) to download the published GitHub release
// on the bastion, or "local" to upload a linux binary built on the operator
// machine. Version pins the release to install; when empty the bastion gets
// the same version the operator is running, or the latest release when the
// operator runs a dev build. The OCFP_CLI_SOURCE and OCFP_CLI_VERSION
// environment variables override both fields.
//
// Trust names the signing roots the bastion's ocfp trusts. It is "release"
// (the default) for the shipped roots, or "test" for a lab whose releases
// are signed with the public test root, which installs the lab binary that
// make build-lab builds, from the local source. A release never trusts the
// test root, so "test" with the release source is refused. Trust comes
// only from the operator's own bloc config. No environment variable sets
// it, and nothing a managing system sends can choose it, because whoever
// chooses a bastion's trust root could lower it.
type OCFPCLIConfig struct {
	Source  string `json:"source,omitempty"  mapstructure:"source"  yaml:"source,omitempty"`
	Version string `json:"version,omitempty" mapstructure:"version" yaml:"version,omitempty"`
	Trust   string `json:"trust,omitempty"   mapstructure:"trust"   yaml:"trust,omitempty"`
}

// BastionWorkerConfig configures the bloc worker's enrollment on the
// bastion. The bootstrap installs the enrollment service, which asks the
// bloc's managing system to enroll the bastion, and a person approves it
// in the bloc's workers panel.
type BastionWorkerConfig struct {
	// Enrollment is the enrollment address the bastion's enrollment
	// service uses to find its managing system. The
	// OCFP_WORKER_ENROLLMENT environment variable overrides it. See
	// EnrollmentSetting.
	Enrollment string `json:"enrollment,omitempty" mapstructure:"enrollment" yaml:"enrollment,omitempty"`
}

// EnvWorkerEnrollment names the environment variable that overrides
// bastion.worker.enrollment.
const EnvWorkerEnrollment = "OCFP_WORKER_ENROLLMENT"

// EnrollmentSetting returns the enrollment address that the environment
// or the bloc's config sets, trimmed of white space, and which of the two
// set it. The environment wins. Both are empty when neither sets one.
// It does not check the address's form, which the caller does.
func (w BastionWorkerConfig) EnrollmentSetting(getenv func(string) string) (string, string) {
	if v := strings.TrimSpace(getenv(EnvWorkerEnrollment)); v != "" {
		return v, EnvWorkerEnrollment
	}

	if v := strings.TrimSpace(w.Enrollment); v != "" {
		return v, "bastion.worker.enrollment"
	}

	return "", ""
}

// ToolOverride allows overriding advanced tool properties.
type ToolOverride struct {
	URL            string `json:"url,omitempty"            mapstructure:"url"            yaml:"url,omitempty"`
	Version        string `json:"version,omitempty"        mapstructure:"version"        yaml:"version,omitempty"`
	VersionURL     string `json:"versionUrl,omitempty"     mapstructure:"versionUrl"     yaml:"versionUrl,omitempty"`
	VersionPattern string `json:"versionPattern,omitempty" mapstructure:"versionPattern" yaml:"versionPattern,omitempty"`
	URLTemplate    string `json:"urlTemplate,omitempty"    mapstructure:"urlTemplate"    yaml:"urlTemplate,omitempty"`
	Dest           string `json:"dest,omitempty"           mapstructure:"dest"           yaml:"dest,omitempty"`
	Mode           uint32 `json:"mode,omitempty"           mapstructure:"mode"           yaml:"mode,omitempty"`
	Sudo           *bool  `json:"sudo,omitempty"           mapstructure:"sudo"           yaml:"sudo,omitempty"`
	Extract        *bool  `json:"extract,omitempty"        mapstructure:"extract"        yaml:"extract,omitempty"`
	InstallCommand string `json:"installCommand,omitempty" mapstructure:"installCommand" yaml:"installCommand,omitempty"`
	InstallScript  string `json:"installScript,omitempty"  mapstructure:"installScript"  yaml:"installScript,omitempty"`
	VerifyCommand  string `json:"verifyCommand,omitempty"  mapstructure:"verifyCommand"  yaml:"verifyCommand,omitempty"`
	PathAddition   string `json:"pathAddition,omitempty"   mapstructure:"pathAddition"   yaml:"pathAddition,omitempty"`
	Cleanup        string `json:"cleanup,omitempty"        mapstructure:"cleanup"        yaml:"cleanup,omitempty"`
}

// CFPluginOverride allows overriding CF plugin properties.
type CFPluginOverride struct {
	GitHubRepo string `json:"githubRepo,omitempty" mapstructure:"githubRepo" yaml:"githubRepo,omitempty"`
	Version    string `json:"version,omitempty"    mapstructure:"version"    yaml:"version,omitempty"`
	Repo       string `json:"repo,omitempty"       mapstructure:"repo"       yaml:"repo,omitempty"`
	RepoURL    string `json:"repoUrl,omitempty"    mapstructure:"repoUrl"    yaml:"repoUrl,omitempty"`
	Force      *bool  `json:"force,omitempty"      mapstructure:"force"      yaml:"force,omitempty"`
}

// SnapOverride allows overriding snap package properties.
type SnapOverride struct {
	Channel      string `json:"channel,omitempty"      mapstructure:"channel"      yaml:"channel,omitempty"`
	Classic      *bool  `json:"classic,omitempty"      mapstructure:"classic"      yaml:"classic,omitempty"`
	DevMode      *bool  `json:"devMode,omitempty"      mapstructure:"devMode"      yaml:"devMode,omitempty"`
	Dangerous    *bool  `json:"dangerous,omitempty"    mapstructure:"dangerous"    yaml:"dangerous,omitempty"`
	CheckCommand string `json:"checkCommand,omitempty" mapstructure:"checkCommand" yaml:"checkCommand,omitempty"`
}

// BrewOverride allows overriding brew package properties.
type BrewOverride struct {
	Tap          string `json:"tap,omitempty"          mapstructure:"tap"          yaml:"tap,omitempty"`
	Cask         *bool  `json:"cask,omitempty"         mapstructure:"cask"         yaml:"cask,omitempty"`
	Version      string `json:"version,omitempty"      mapstructure:"version"      yaml:"version,omitempty"`
	Options      string `json:"options,omitempty"      mapstructure:"options"      yaml:"options,omitempty"`
	CheckCommand string `json:"checkCommand,omitempty" mapstructure:"checkCommand" yaml:"checkCommand,omitempty"`
}

// Deployment mode constants for development and release configurations.
const (
	DeploymentModeDev     = "dev"
	DeploymentModeRelease = "release"
)

// DeploymentSettings captures global deployment repository configuration and per-deployment overrides.
type DeploymentSettings struct {
	URL     string
	Entries map[string]*DeploymentEntry
}

// DeploymentEntry stores per-deployment overrides (mode, kit_repo, kit_branch) along with the raw configuration.
type DeploymentEntry struct {
	Mode string
	Raw  map[string]interface{}
}

// NewDeploymentSettings creates a deployment settings structure with the provided values.
func NewDeploymentSettings(url string, entries map[string]*DeploymentEntry) *DeploymentSettings {
	if entries == nil {
		entries = make(map[string]*DeploymentEntry)
	}

	return &DeploymentSettings{
		URL:     url,
		Entries: entries,
	}
}

// ModeFor returns the effective mode (dev/release) for a deployment, respecting overrides and global defaults.
func (d *DeploymentSettings) ModeFor(name string) string {
	if d == nil {
		return DeploymentModeDev
	}

	if entry, ok := d.Entries[name]; ok {
		if entry != nil && entry.Mode != "" {
			return entry.Mode
		}
	}

	if d.URL != "" {
		return DeploymentModeRelease
	}

	return DeploymentModeDev
}

// Configured returns all explicitly configured deployment names.
func (d *DeploymentSettings) Configured() []string {
	if d == nil {
		return nil
	}

	names := make([]string, 0, len(d.Entries))
	for name := range d.Entries {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// KitRepoFor returns the git URL of the kit checkout for a dev-mode deployment.
// A per-deployment kit_repo entry wins; otherwise the public genesis-community
// repository is used over HTTPS, so the bastion needs no key to clone it.
func (d *DeploymentSettings) KitRepoFor(name string) string {
	if repo := d.rawString(name, "kit_repo"); repo != "" {
		return repo
	}

	return DefaultKitRepo(name)
}

// KitBranchFor returns the branch the kit checkout should track for a dev-mode
// deployment, or an empty string to follow the repository's default branch.
func (d *DeploymentSettings) KitBranchFor(name string) string {
	return d.rawString(name, "kit_branch")
}

func (d *DeploymentSettings) rawString(name, key string) string {
	if d == nil {
		return ""
	}

	entry, ok := d.Entries[name]
	if !ok || entry == nil || entry.Raw == nil {
		return ""
	}

	value, ok := extractString(entry.Raw[key])
	if !ok {
		return ""
	}

	return strings.TrimSpace(value)
}

// KitName returns the name of the kit a deployment runs, which is the
// deployment's own name except for the autoscaler.
func KitName(deployment string) string {
	if deployment == "autoscaler" {
		return "cf-app-autoscaler"
	}

	return deployment
}

// KitRepoName returns the name of the repository that holds a deployment's
// kit.
func KitRepoName(deployment string) string {
	return KitName(deployment) + "-genesis-kit"
}

// DefaultKitRepo returns the public genesis-community HTTPS URL of a
// deployment's kit.
func DefaultKitRepo(deployment string) string {
	return "https://github.com/genesis-community/" + KitRepoName(deployment) + ".git"
}

// Entry returns the deployment entry if configured.
func (d *DeploymentSettings) Entry(name string) *DeploymentEntry {
	if d == nil {
		return nil
	}

	return d.Entries[name]
}

func parseDeploymentSettings(raw map[string]interface{}) (*DeploymentSettings, error) {
	settings := NewDeploymentSettings("", nil)

	if raw == nil {
		return settings, nil
	}

	for key, value := range raw {
		if key == "url" {
			if value != nil {
				settings.URL = fmt.Sprint(value)
			}

			continue
		}

		entry, err := parseDeploymentEntry(value)
		if err != nil {
			return nil, fmt.Errorf("deployment %s: %w", key, err)
		}

		settings.Entries[key] = entry
	}

	return settings, nil
}

//nolint:unparam // error return for future validation
func parseDeploymentEntry(value interface{}) (*DeploymentEntry, error) {
	entry := &DeploymentEntry{
		Mode: "",
		Raw:  make(map[string]interface{}),
	}

	//nolint:varnamelen // v is idiomatic for type switch
	switch v := value.(type) {
	case nil:
		// No overrides
	case string:
		entry.Mode = normalizeDeploymentMode(v)
	case map[string]interface{}:
		entry.Raw = copyStringInterfaceMap(v)
		if mode, ok := extractString(v["mode"]); ok {
			entry.Mode = normalizeDeploymentMode(mode)
		}
	case map[interface{}]interface{}:
		expanded := convertInterfaceKeyMap(v)

		entry.Raw = expanded
		if mode, ok := extractString(expanded["mode"]); ok {
			entry.Mode = normalizeDeploymentMode(mode)
		}
	default:
		entry.Mode = normalizeDeploymentMode(fmt.Sprint(v))
	}

	return entry, nil
}

func copyStringInterfaceMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return nil
	}

	out := make(map[string]interface{}, len(src))
	for k, v := range src {
		out[k] = v
	}

	return out
}

func convertInterfaceKeyMap(src map[interface{}]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(src))
	for k, v := range src {
		out[fmt.Sprint(k)] = v
	}

	return out
}

func extractString(value interface{}) (string, bool) {
	if value == nil {
		return "", false
	}

	//nolint:varnamelen // v is idiomatic for type switch
	switch v := value.(type) {
	case string:
		return v, true
	case []byte:
		return string(v), true
	default:
		return fmt.Sprint(v), true
	}
}

func normalizeDeploymentMode(value string) string {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case DeploymentModeRelease:
		return DeploymentModeRelease
	case DeploymentModeDev:
		return DeploymentModeDev
	default:
		return ""
	}
}

// AvailabilityZone configuration.
type AvailabilityZone struct {
	Zone            string `json:"zone,omitempty"            mapstructure:"zone"            yaml:"zone,omitempty"`
	CloudProperties string `json:"cloudProperties,omitempty" mapstructure:"cloudProperties" yaml:"cloudProperties,omitempty"`
}

// FQDNConfig represents the FQDN configuration with base domain and per-environment FQDNs.
type FQDNConfig struct {
	Base string            `json:"base" mapstructure:"base" yaml:"base,omitempty"`
	Mgmt map[string]string `json:"mgmt" mapstructure:"mgmt" yaml:"mgmt,omitempty"`
	OCF  map[string]string `json:"ocf"  mapstructure:"ocf"  yaml:"ocf,omitempty"`
}

// UnmarshalYAML handles fqdns.base being either a string or a single-element
// YAML sequence, coercing the latter into a plain string so callers always see
// FQDNConfig.Base as a string.
func (f *FQDNConfig) UnmarshalYAML(data []byte) error {
	type aux struct {
		Base interface{}       `yaml:"base"`
		Mgmt map[string]string `yaml:"mgmt"`
		OCF  map[string]string `yaml:"ocf"`
	}

	var raw aux

	decodeErr := yaml.Unmarshal(data, &raw)
	if decodeErr != nil {
		return yaml.In("fqdns config", decodeErr)
	}

	f.Mgmt = raw.Mgmt
	f.OCF = raw.OCF

	switch baseValue := raw.Base.(type) {
	case nil:
		f.Base = ""
	case string:
		f.Base = baseValue
	case []interface{}:
		if len(baseValue) == 0 {
			f.Base = ""
		} else {
			element, ok := baseValue[0].(string)
			if !ok {
				return fmt.Errorf("%w: got %T", ErrFQDNBaseElementString, baseValue[0])
			}

			f.Base = element
		}
	default:
		return fmt.Errorf("%w: got %T", ErrFQDNBaseInvalidType, baseValue)
	}

	return nil
}

// Configuration caching for performance optimization.
var (
	configMutex   sync.RWMutex                     //nolint:gochecknoglobals // package-level cache lock for performance
	cachedConfigs = make(map[string]*cachedConfig) //nolint:gochecknoglobals // package-level cache for configs
)

type cachedConfig struct {
	config   *Config
	modTime  time.Time
	filePath string
}

// Load loads configuration with default parameters.
func Load() (*Config, error) {
	return LoadWithParams("", "")
}

// LoadWithParams loads configuration from file or defaults.
func LoadWithParams(configFile string, blocName string) (*Config, error) {
	// Determine config file path
	configPath := determineConfigPath(configFile)

	// If configPath is empty, return an error
	if configPath == "" {
		return nil, ErrNoConfigFile
	}

	// If blocName is empty, return an error
	if blocName == "" {
		return nil, ErrNoBlocName
	}

	// Try to get from cache first
	if cachedCfg := getCachedConfig(configPath, blocName); cachedCfg != nil {
		return cachedCfg, nil
	}

	// Load configuration
	cfg, err := loadConfiguration(configPath, blocName)
	if err != nil {
		return nil, err
	}

	err = finishLoading(cfg, configPath, blocName)
	if err != nil {
		return nil, err
	}

	// Cache the configuration
	cacheConfiguration(configPath, blocName, cfg)

	return cfg, nil
}

// LoadBlocFromFile loads blocName from configFile, which defines it either in
// its blocs: map or as a flat file: a file whose top-level name is blocName
// and whose top-level provider is set. A blocs: map entry wins over a flat
// bloc of the same name. These are the two forms the bloc inventory accepts,
// so a bloc the inventory lists from a file can be loaded from that file.
//
// The bloc goes through the same defaults, validation, network catalog, and
// key merge as one loaded by LoadWithParams. The result is not cached:
// LoadWithParams reads only blocs: maps, and a cached flat bloc would change
// what it returns.
func LoadBlocFromFile(configFile, blocName string) (*Config, error) {
	if configFile == "" {
		return nil, ErrNoConfigFile
	}

	if blocName == "" {
		return nil, ErrNoBlocName
	}

	cfg, err := loadConfigFromFile(configFile, blocName)
	if err != nil {
		// A null blocs: map entry is a broken definition of this bloc, not
		// an absent one, so a flat bloc never stands in for it.
		if errors.Is(err, ErrBlocDefinitionEmpty) {
			return nil, err
		}

		flat, ok := loadFlatConfigFromFile(configFile, blocName)
		if !ok {
			return nil, err
		}

		cfg = flat
	}

	err = finishLoading(cfg, configFile, blocName)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

// loadFlatConfigFromFile reads configPath as a flat bloc config. It reports
// false when the file cannot be read or parsed as one, or when it is not a
// flat config for blocName, which needs a top-level name equal to blocName
// and a top-level provider, the test the bloc inventory applies. The caller
// then reports its own error for the file.
func loadFlatConfigFromFile(configPath, blocName string) (*Config, bool) {
	var flat Config

	err := loadFromFile(configPath, &flat)
	if err != nil || flat.Name != blocName || flat.Provider == "" {
		return nil, false
	}

	return &flat, true
}

// finishLoading takes a bloc config that has been read from configPath
// through defaults and validation, builds its network catalog, and merges
// its keys from state.
func finishLoading(cfg *Config, configPath, blocName string) error {
	cfg.SourcePath = configPath

	// Process loaded configuration
	err := processConfiguration(cfg)
	if err != nil {
		return err
	}

	// Build this bloc's netlayout strategy catalog (built-ins plus any
	// network.strategyPaths definitions) now that cfg.Provider is resolved,
	// then eagerly resolve the reserved-IP layout so an unknown or shadowed
	// strategy name fails loudly here rather than surfacing later inside
	// vault/bootstrap.
	cfg.NetworkCatalog, err = netlayout.BuildCatalog(cfg.Network.StrategyPaths, filepath.Dir(configPath))
	if err != nil {
		return err
	}

	if _, resolveErr := cfg.ResolveReservedIPLayout(); resolveErr != nil {
		return resolveErr
	}

	// Merge keys from state file for portability
	mergeKeysFromState(cfg, blocName)

	return nil
}

// mergeKeysFromState loads keys from state.yml and merges them into the config.
// State file keys take precedence over config file keys. A bloc whose entry
// in state.yml is null holds no keys.
func mergeKeysFromState(cfg *Config, blocName string) {
	state, stateErr := LoadState()
	if stateErr != nil {
		return
	}

	blocState, ok := state.Blocs[blocName]
	if !ok || blocState == nil || blocState.Keys == nil {
		return
	}

	if cfg.Keys == nil {
		cfg.Keys = make(map[string]string)
	}

	for k, v := range blocState.Keys {
		cfg.Keys[k] = v
	}
}

// getCachedConfig retrieves configuration from cache if available and not stale.
func getCachedConfig(configPath, blocName string) *Config {
	if configPath == "" {
		return nil
	}

	configMutex.RLock()
	defer configMutex.RUnlock()

	cacheKey := configPath + ":" + blocName

	cached, exists := cachedConfigs[cacheKey]
	if !exists {
		return nil
	}

	// Check if file has been modified since caching
	stat, err := os.Stat(configPath)
	if err == nil {
		if stat.ModTime().Equal(cached.modTime) {
			return cached.config
		}
	}

	return nil
}

// loadConfiguration loads the configuration from file or creates empty config.
func loadConfiguration(configPath, blocName string) (*Config, error) {
	if configPath == "" {
		return createEmptyConfig(), nil
	}

	return loadConfigFromFile(configPath, blocName)
}

func createEmptyConfig() *Config {
	return &Config{
		Network: NetworkConfig{
			DNS: []string{},
		},
		Bastion: Bastion{
			Genesis:           Genesis{},
			Git:               GitConfig{User: GitUser{}},
			Tools:             OverrideSets{Enable: []string{}, Disable: []string{}},
			CFPlugins:         OverrideSets{Enable: []string{}, Disable: []string{}},
			Snaps:             OverrideSets{Enable: []string{}, Disable: []string{}},
			Brews:             OverrideSets{Enable: []string{}, Disable: []string{}},
			ToolOverrides:     map[string]ToolOverride{},
			CFPluginOverrides: map[string]CFPluginOverride{},
			SnapOverrides:     map[string]SnapOverride{},
			BrewOverrides:     map[string]BrewOverride{},
		},
		Genesis:           Genesis{},
		Deployments:       NewDeploymentSettings("", nil),
		DNS:               []string{},
		AZs:               map[string]AvailabilityZone{},
		Routers:           ComponentConfig{},
		Cells:             ComponentConfig{},
		FQDNs:             &FQDNConfig{Mgmt: map[string]string{}, OCF: map[string]string{}},
		S3:                map[string]string{},
		AllowedIngressIPs: []string{},
		Subnets:           []Subnet{},
		LBs:               map[string]LBService{},
		Users:             map[string]string{},
		Blobstore: BlobstoreConfig{
			BoshBlobstore: BucketSettings{},
			CFBuildpacks:  BucketSettings{},
			CFDroplets:    BucketSettings{},
			CFAppPackages: BucketSettings{},
		},
		Keys: map[string]string{},
	}
}

func loadConfigFromFile(configPath, blocName string) (*Config, error) {
	configFileData := &ConfigFile{
		Debug:   false,
		Verbose: false,
		Blocs:   map[string]*Config{},
	}

	err := loadFromFile(configPath, configFileData)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from %s: %w", configPath, err)
	}

	blocConfig, exists := configFileData.Blocs[blocName]
	if !exists {
		return nil, ErrBlocNotFound(blocName, configPath)
	}

	if blocConfig == nil {
		return nil, fmt.Errorf("%w: bloc '%s' in configuration file %s", ErrBlocDefinitionEmpty, blocName, configPath)
	}

	if blocConfig.Name == "" {
		blocConfig.Name = blocName
	}

	mergePVEDefaults(blocConfig, configFileData.PVE)
	mergeTailscaleDefaults(blocConfig, configFileData.Tailscale)
	mergeCloudflareDefaults(blocConfig, configFileData.Cloudflare)
	mergeIngressDefaults(blocConfig, configFileData.Ingress)

	return blocConfig, nil
}

// processConfiguration applies defaults, overrides, and validates the config.
func processConfiguration(cfg *Config) error {
	var err error

	cfg.Deployments, err = parseDeploymentSettings(cfg.DeploymentsData)
	if err != nil {
		return fmt.Errorf("invalid deployments configuration: %w", err)
	}

	cfg.DeploymentsData = nil

	// Determine provider
	provider := cfg.Provider
	if provider == "" {
		provider = cfg.IaaS
	}

	if provider == "" {
		provider = viper.GetString("iaas")
	}

	// Apply provider defaults
	err = applyDefaults(cfg, provider)
	if err != nil {
		return err
	}

	// Override with viper values (from flags/env)
	if viper.GetString("iaas") != "" {
		cfg.IaaS = viper.GetString("iaas")
	}

	if viper.GetString("provider") != "" {
		cfg.Provider = viper.GetString("provider")
	}

	if viper.GetString("region") != "" {
		cfg.Region = viper.GetString("region")
	}

	warnUnusedJumpboxUsers(cfg, os.Stderr)

	// Validate configuration
	err = validate(cfg)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	return nil
}

// warnUnusedJumpboxUsers tells the operator that the jumpbox users in the bloc
// config do nothing, and where the jumpbox takes its users from instead. It
// names the fields and never repeats an entry.
func warnUnusedJumpboxUsers(cfg *Config, warnW io.Writer) {
	warn := func(field string) {
		_, _ = fmt.Fprintf(warnW, "WARNING: bloc %s: %s is no longer used; the management services job sets "+
			"the jumpbox users, and without that job they go under params.users in the jumpbox env file\n",
			cfg.Name, field)
	}

	if len(cfg.Jumpbox.Users) > 0 {
		warn("jumpbox.users")
	}

	if len(cfg.Users) > 0 {
		warn("users")
	}
}

// cacheConfiguration stores the configuration in cache.
func cacheConfiguration(configPath, blocName string, cfg *Config) {
	if configPath == "" {
		return
	}

	configMutex.Lock()
	defer configMutex.Unlock()

	cacheKey := configPath + ":" + blocName

	stat, err := os.Stat(configPath)
	if err == nil {
		cachedConfigs[cacheKey] = &cachedConfig{
			config:   cfg,
			modTime:  stat.ModTime(),
			filePath: configPath,
		}
	}
}

// ListBlocNames returns the sorted names of all blocs defined in the config file.
// Returns an empty slice (not an error) if the file doesn't exist or has no blocs.
func ListBlocNames(configFile string) ([]string, error) {
	path := determineConfigPath(configFile)
	if path == "" {
		return nil, nil
	}

	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}

	var cfgFile ConfigFile

	err := loadFromFile(path, &cfgFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from %s: %w", path, err)
	}

	names := make([]string, 0, len(cfgFile.Blocs))
	for name := range cfgFile.Blocs {
		names = append(names, name)
	}

	sort.Strings(names)

	return names, nil
}

// defaultConfigPath resolves the default config.yml location for this
// process, without honoring the -c/--config override or the current-
// directory config/config.yml fallback: ConfigHome()/config.yml, or the
// pre-migration OcfpHome()/config.yml when only that exists. Returns "" if
// ConfigHome() cannot be determined (e.g. os.UserHomeDir failed).
func defaultConfigPath() string {
	configHome := ConfigHome()
	if configHome == "" {
		return ""
	}

	newPath := filepath.Join(configHome, "config.yml")
	legacyPath := filepath.Join(OcfpHome(), "config.yml")

	path, _ := ResolveExisting(newPath, legacyPath)

	return path
}

// ConfigPathEnv names the environment variable that overrides the directory
// searched first for config.yml.
const ConfigPathEnv = "OCFP_CONFIG_PATH"

// ConfigSearchDirs returns the directories searched for config.yml, in
// precedence order: the OCFP_CONFIG_PATH directory when it is set, else the
// directory holding the default config.yml (the config home, or the legacy
// home when only that has a config.yml); then the repo's ./config directory;
// then the current directory. The root command searches these for the config
// it loads, and the bloc inventory scans them for every bloc they define, so
// the two cannot disagree about where config lives.
func ConfigSearchDirs() []string {
	dirs := make([]string, 0, 3) //nolint:mnd // the three search locations

	if dir := os.Getenv(ConfigPathEnv); dir != "" {
		dirs = append(dirs, dir)
	} else if path := defaultConfigPath(); path != "" {
		dirs = append(dirs, filepath.Dir(path))
	}

	return append(dirs, "config", ".")
}

// determineConfigPath determines the configuration file path.
func determineConfigPath(configFile string) string {
	// Priority 1: Explicit config file
	if configFile != "" {
		return configFile
	}

	// Priority 2: Default config file at ConfigHome()/config.yml, falling
	// back to the pre-migration ~/.ocfp/config.yml when only that exists.
	if defaultPath := defaultConfigPath(); defaultPath != "" {
		_, err := os.Stat(defaultPath)
		if err == nil {
			return defaultPath
		}
	}

	// Priority 3: Check in local config/config.yml
	_, err := os.Stat("config/config.yml")
	if err == nil {
		return "config/config.yml"
	}

	return ""
}

// loadFromFile loads configuration from a YAML file.
func loadFromFile(path string, target interface{}) error {
	err := security.ValidateConfigPath(path)
	if err != nil {
		return fmt.Errorf("invalid config path: %w", err)
	}

	data, err := os.ReadFile(path) // #nosec G304 - path is validated above
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}

	err = yaml.Unmarshal(data, target)
	if err != nil {
		return fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return nil
}

// applyDefaults applies provider-specific defaults.
func applyDefaults(cfg *Config, provider string) error {
	// Resolver convergence runs before any provider pass so the provider
	// public-resolver fallbacks below only fire when the bloc set nothing.
	applyDNSDefaults(cfg)

	switch strings.ToLower(provider) {
	case providerStackIT:
		applyStackitDefaults(cfg)
	case "openstack":
		applyOpenStackDefaults(cfg)
	case "aws":
		applyAWSDefaults(cfg)
	case "azure":
		applyAzureDefaults(cfg)
	case "gcp":
		applyGCPDefaults(cfg)
	case "pve":
		applyPVEDefaults(cfg)
	}

	// Apply common defaults
	if cfg.Bastion.SSHUser == "" {
		cfg.Bastion.SSHUser = "ubuntu"
	}

	applyGenesisDefaults(cfg)
	applyBastionGenesisDefaults(cfg)
	cfg.Artifacts.CloudDefaults(provider, cfg.Bastion.Image)
	cfg.Artifacts.Defaults()
	applyBastionDataDefaults(cfg, provider)

	return nil
}

// applyDNSDefaults converges network.dns / network.dnsServers /
// network.dns_servers onto both NetworkConfig fields, then lets the
// bloc-level dns list (what the vault populate writes into the network and
// subnet records) inherit the network resolvers when the operator set only
// the network-scoped key. Without this a carved subnet record falls back to
// its gateway address, which nothing answers DNS on.
func applyDNSDefaults(cfg *Config) {
	cfg.Network.normalizeDNS()

	if len(cfg.DNS) == 0 && len(cfg.Network.DNSServers) > 0 {
		cfg.DNS = slices.Clone(cfg.Network.DNSServers)
	}
}

// applyPVEDefaults applies Proxmox-specific defaults. The bastion flavor
// names a preset from internal/cpi/pve (small, medium, large, xlarge,
// bastion, bosh, artifacts); "bastion" is the preset sized for the jump
// host. A non-empty flavor is also what marks the bastion as enabled for the
// artifacts validator, so leaving it unset made artifacts.enabled fail load.
func applyPVEDefaults(cfg *Config) {
	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "bastion"
	}
}

// applyGenesisDefaults applies defaults for the global Genesis configuration.
func applyGenesisDefaults(cfg *Config) {
	// Enable Genesis by default if not explicitly configured
	if !cfg.Genesis.Enabled && cfg.Bastion.Genesis.Enabled {
		// Bastion-specific Genesis config takes precedence
		cfg.Genesis = cfg.Bastion.Genesis
	} else if !cfg.Genesis.Enabled && !cfg.Bastion.Genesis.Enabled {
		// Neither global nor bastion-specific is explicitly enabled, enable by default
		cfg.Genesis.Enabled = true
	}

	if cfg.Genesis.Repo == "" {
		cfg.Genesis.Repo = DefaultGenesisRepo
	}

	if cfg.Genesis.Branch == "" {
		cfg.Genesis.Branch = DefaultGenesisBranch
	}

	if cfg.Genesis.VersionPrefix == "" {
		// Pack version must be semver-parseable (genesis `semver`/`new_enough`
		// reject "x"/"-dev"); the dev line is identified by Branch, not version.
		cfg.Genesis.VersionPrefix = DefaultGenesisVersionPrefix
	}
}

// applyBastionGenesisDefaults applies defaults for the bastion-specific Genesis configuration.
func applyBastionGenesisDefaults(cfg *Config) {
	if !cfg.Bastion.Genesis.Enabled {
		return
	}

	if cfg.Bastion.Genesis.Repo == "" {
		cfg.Bastion.Genesis.Repo = DefaultGenesisRepo
	}

	if cfg.Bastion.Genesis.Branch == "" {
		cfg.Bastion.Genesis.Branch = DefaultGenesisBranch
	}

	if cfg.Bastion.Genesis.VersionPrefix == "" {
		cfg.Bastion.Genesis.VersionPrefix = DefaultGenesisVersionPrefix
	}
}

// applyStackitDefaults applies STACKIT-specific defaults.
func applyStackitDefaults(cfg *Config) {
	// Default region for STACKIT if not specified via config or flags
	if cfg.Region == "" {
		cfg.Region = "eu01"
	}

	if cfg.Network.CIDR == "" && cfg.Network.NetworkCIDR == "" {
		cfg.Network.NetworkCIDR = "10.4.0.0/20"
	}

	if len(cfg.DNS) == 0 {
		cfg.DNS = []string{dnsCloudflare, "8.8.8.8"}
	}

	if len(cfg.Network.DNS) == 0 && len(cfg.Network.DNSServers) == 0 {
		cfg.Network.DNS = []string{dnsCloudflare, "8.8.8.8"}
		cfg.Network.DNSServers = []string{dnsCloudflare, "8.8.8.8"}
	}

	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "g1a.2d"
	}

	if cfg.Bastion.Image == "" && cfg.Bastion.OS != "" && cfg.Bastion.OSVersion != "" {
		cfg.Bastion.Image = fmt.Sprintf("%s %s", cfg.Bastion.OS, cfg.Bastion.OSVersion)
	} else if cfg.Bastion.Image == "" {
		cfg.Bastion.Image = "Ubuntu 22.04"
		cfg.Bastion.OS = "Ubuntu"
		cfg.Bastion.OSVersion = "22.04"
	}

	// Default availability zones for STACKIT
	if len(cfg.AZs) == 0 {
		cfg.AZs = map[string]AvailabilityZone{
			"eu01-1": {Zone: "eu01-1", CloudProperties: `{"availability_zone": "eu01-1"}`},
			"eu01-2": {Zone: "eu01-2", CloudProperties: `{"availability_zone": "eu01-2"}`},
			"eu01-3": {Zone: "eu01-3", CloudProperties: `{"availability_zone": "eu01-3"}`},
		}

		// No default lifecycle/versioning; leave disabled unless configured
	}

	// Auto-generate 3 ocfp subnets if not configured
	// This ensures vault populate has the correct subnet structure
	if len(cfg.Subnets) == 0 {
		// First try to copy from Network.Subnets (populated by bootstrap)
		if len(cfg.Network.Subnets) > 0 {
			cfg.Subnets = cfg.Network.Subnets
		} else {
			// Generate 3 default ocfp subnets carved from network CIDR
			cfg.Subnets = generateDefaultSubnets(cfg)
		}
	}
}

// FormatAvailabilityZone returns an AZ name for the given provider, region, and index.
// AWS/GCP/Azure use letter suffixes (e.g., us-east-1a, us-east-1b).
// STACKIT uses numeric suffixes with a dash (e.g., eu01-1, eu01-2).
func FormatAvailabilityZone(provider, region string, index int) string {
	if strings.EqualFold(provider, providerStackIT) {
		return fmt.Sprintf("%s-%d", region, index+1)
	}

	if strings.EqualFold(provider, "gcp") {
		if len(region) > 2 && region[len(region)-2] == '-' && region[len(region)-1] >= 'a' && region[len(region)-1] <= 'z' {
			region = region[:len(region)-2]
		}

		if index < 0 || index > 25 {
			return fmt.Sprintf("%s-%d", region, index)
		}

		return region + "-" + string(rune('a'+index))
	}
	// AWS, GCP, Azure, and other providers use letter suffixes
	if index < 0 || index > 25 {
		return fmt.Sprintf("%s-%d", region, index)
	}

	suffix := string('a' + int32(index)) // #nosec -- bounds checked above

	return region + suffix
}

// generateDefaultSubnets generates 3 ocfp subnets carved from the network CIDR.
// This matches the Perl implementation behavior of creating ocfp-0, ocfp-1, ocfp-2
// subnets across 3 availability zones. AZ names are formatted per provider convention.
func generateDefaultSubnets(cfg *Config) []Subnet {
	// Determine parent network CIDR
	parentCIDR := cfg.Network.CIDR
	if parentCIDR == "" {
		parentCIDR = cfg.Network.NetworkCIDR
	}

	if parentCIDR == "" {
		parentCIDR = "10.4.0.0/20" // Default STACKIT network
	}

	// Determine provider for AZ formatting
	provider := cfg.Provider
	if provider == "" {
		provider = cfg.IaaS
	}

	// Carve parent /20 network into 4 /22 subnets, skip first (reserved)
	carvedSubnets := splitNetworkCIDR(parentCIDR, subnetSplitCount)
	if len(carvedSubnets) < subnetSplitCount {
		// Fallback: use full network if carving fails
		return []Subnet{{Name: "ocfp-0", CIDR: parentCIDR, Type: "ocfp", AvailabilityZone: FormatAvailabilityZone(provider, cfg.Region, 0)}}
	}

	// Use subnets [1], [2], [3] (skip [0] as reserved)
	subnets := make([]Subnet, 0, subnetReservedCount)

	for i := range subnetReservedCount {
		subnets = append(subnets, Subnet{
			Name:             fmt.Sprintf("ocfp-%d", i),
			CIDR:             carvedSubnets[i+1], // Skip first subnet
			Type:             "ocfp",
			AvailabilityZone: FormatAvailabilityZone(provider, cfg.Region, i),
		})
	}

	return subnets
}

// splitNetworkCIDR splits a parent CIDR into N equal subnets.
// This is a simplified version for config layer use without circular dependencies.
func splitNetworkCIDR(parentCIDR string, count int) []string {
	// Parse parent CIDR
	parts := strings.Split(parentCIDR, "/")
	if len(parts) != cidrPartCount {
		return nil
	}

	// Parse prefix length
	var prefixLen int

	_, err := fmt.Sscanf(parts[1], "%d", &prefixLen)
	if err != nil {
		return nil
	}

	// Calculate new prefix length for carved subnets
	// For /20 split into 4 subnets = /22 (20 + 2 bits)
	bitsNeeded := 0
	for (1 << bitsNeeded) < count {
		bitsNeeded++
	}

	newPrefixLen := prefixLen + bitsNeeded

	if newPrefixLen > maxPrefixLen {
		return nil // Invalid split
	}

	// Parse base IP
	ipParts := strings.Split(parts[0], ".")
	if len(ipParts) != ipOctetCount {
		return nil
	}

	var octets [ipOctetCount]int
	for i, part := range ipParts {
		_, err := fmt.Sscanf(part, "%d", &octets[i])
		if err != nil {
			return nil
		}

		if octets[i] < 0 || octets[i] > octetBitmask {
			return nil
		}
	}

	// Convert to uint32 — each octet is now bounded to [0, 255] so the
	// cast cannot silently wrap.
	baseIP := uint32(octets[0])<<octetShift24 | uint32(octets[1])<<octetShift16 | uint32(octets[2])<<octetShift8 | uint32(octets[3]) // #nosec G115 -- octets bounded to [0,255] above, cast cannot wrap

	// Calculate subnet size
	subnetSize := uint32(1) << (maxPrefixLen - newPrefixLen)

	// Generate carved subnets
	result := make([]string, count)
	for i := range count {
		subnetIP := baseIP + uint32(i)*subnetSize
		result[i] = fmt.Sprintf("%d.%d.%d.%d/%d",
			(subnetIP>>octetShift24)&octetBitmask,
			(subnetIP>>octetShift16)&octetBitmask,
			(subnetIP>>octetShift8)&octetBitmask,
			subnetIP&octetBitmask,
			newPrefixLen,
		)
	}

	return result
}

// applyOpenStackDefaults applies OpenStack-specific defaults.
func applyOpenStackDefaults(cfg *Config) {
	if cfg.Network.CIDR == "" && cfg.Network.NetworkCIDR == "" {
		cfg.Network.NetworkCIDR = defaultNetworkCIDR
	}

	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "t1.small"
	}
}

// applyAWSDefaults applies AWS-specific defaults.
func applyAWSDefaults(cfg *Config) {
	// Map vpc_cidr_block to Network.CIDR if specified
	if cfg.VPCCIDRBlock != "" && cfg.Network.CIDR == "" {
		cfg.Network.CIDR = cfg.VPCCIDRBlock
	}

	if cfg.Network.CIDR == "" && cfg.Network.NetworkCIDR == "" {
		cfg.Network.NetworkCIDR = defaultNetworkCIDR
	}

	if len(cfg.DNS) == 0 {
		cfg.DNS = []string{dnsCloudflare, "8.8.8.8"}
	}

	if len(cfg.Network.DNS) == 0 && len(cfg.Network.DNSServers) == 0 {
		cfg.Network.DNS = []string{dnsCloudflare, "8.8.8.8"}
		cfg.Network.DNSServers = []string{dnsCloudflare, "8.8.8.8"}
	}

	// Apply instanceType alias for AWS (prefer instanceType over flavor if both set)
	if cfg.Bastion.InstanceType != "" {
		cfg.Bastion.Flavor = cfg.Bastion.InstanceType
	}

	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "t3.large"
	}

	if cfg.Bastion.RootDiskSize == 0 {
		cfg.Bastion.RootDiskSize = 10
	}

	if cfg.Bastion.Image == "" && cfg.Bastion.OS == "" {
		cfg.Bastion.OS = "Ubuntu"
		cfg.Bastion.OSVersion = "24.04"
		cfg.Bastion.Image = "Ubuntu 24.04"
	}

	applyAWSSubnetDefaults(cfg)
}

// applyAWSSubnetDefaults populates cfg.Subnets for AWS when not configured.
// Mirrors applyStackitDefaults behavior.
func applyAWSSubnetDefaults(cfg *Config) {
	if len(cfg.Subnets) == 0 && len(cfg.Network.Subnets) > 0 {
		cfg.Subnets = cfg.Network.Subnets
	}

	if len(cfg.Subnets) == 0 {
		cfg.Subnets = generateDefaultSubnets(cfg)
	}
}

// applyAzureDefaults applies Azure-specific defaults.
func applyAzureDefaults(cfg *Config) {
	if cfg.Network.CIDR == "" && cfg.Network.NetworkCIDR == "" {
		cfg.Network.NetworkCIDR = defaultNetworkCIDR
	}

	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "Standard_B2s"
	}
}

// applyGCPDefaults applies GCP-specific defaults.
func applyGCPDefaults(cfg *Config) {
	if cfg.Network.CIDR == "" && cfg.Network.NetworkCIDR == "" {
		cfg.Network.NetworkCIDR = defaultNetworkCIDR
	}

	if cfg.Bastion.Flavor == "" {
		cfg.Bastion.Flavor = "e2-small"
	}
}

// GetDeploymentsURL returns the global deployments repository URL if configured.
func (cfg *Config) GetDeploymentsURL() string {
	if cfg == nil || cfg.Deployments == nil {
		return ""
	}

	return cfg.Deployments.URL
}

// GetDeploymentMode returns the effective deployment mode for the provided name.
func (cfg *Config) GetDeploymentMode(name string) string {
	if cfg == nil || cfg.Deployments == nil {
		return DeploymentModeDev
	}

	return cfg.Deployments.ModeFor(name)
}

// GetDeploymentKitRepo returns the kit repository URL for a dev-mode deployment.
func (cfg *Config) GetDeploymentKitRepo(name string) string {
	if cfg == nil || cfg.Deployments == nil {
		return DefaultKitRepo(name)
	}

	return cfg.Deployments.KitRepoFor(name)
}

// GetDeploymentKitBranch returns the kit branch for a dev-mode deployment, or "" for the default branch.
func (cfg *Config) GetDeploymentKitBranch(name string) string {
	if cfg == nil || cfg.Deployments == nil {
		return ""
	}

	return cfg.Deployments.KitBranchFor(name)
}

// GetConfiguredDeployments returns the configured deployment identifiers.
func (cfg *Config) GetConfiguredDeployments() []string {
	if cfg == nil || cfg.Deployments == nil {
		return nil
	}

	return cfg.Deployments.Configured()
}

// validate validates the configuration.
func validate(cfg *Config) error {
	// Config-schema guard: reject configs declaring a schema newer than this
	// binary supports before any other validation runs, so the error names
	// the real cause (stale binary) rather than a confusing downstream
	// failure caused by fields this build doesn't understand yet. 0/absent
	// always passes.
	if cfg.ConfigSchema > SupportedConfigSchema {
		return ErrConfigSchemaTooNew(cfg.ConfigSchema, SupportedConfigSchema)
	}

	// Required fields
	if cfg.Provider == "" && cfg.IaaS == "" {
		return ErrProviderOrIaasRequired
	}

	// Set provider from iaas if not set
	if cfg.Provider == "" {
		cfg.Provider = cfg.IaaS
	}

	if cfg.IaaS == "" {
		cfg.IaaS = cfg.Provider
	}

	if err := validateProvider(cfg.Provider); err != nil {
		return err
	}

	if err := cfg.ValidateCloudEgress(); err != nil {
		return err
	}

	// Validate bloc-scoped blobstore config (mode/endpoint/credentials).
	err := cfg.Blobstore.Validate()
	if err != nil {
		return fmt.Errorf("blobstore config: %w", err)
	}

	// Validate the merged tailscale config (mutual exclusion of literal
	// auth_key vs auth_key_vault_path).
	err = cfg.Tailscale.Validate()
	if err != nil {
		return err
	}

	err = validateCloudflareAndEgress(cfg)
	if err != nil {
		return err
	}

	err = ValidateIngress(cfg)
	if err != nil {
		return err
	}

	err = errors.Join(cfg.Bastion.Validate(), cfg.Teardown.Validate(), cfg.Shield.Validate())
	if err != nil {
		return err
	}

	for _, warning := range cfg.Bastion.KeyWarnings(cfg.Name) {
		_, _ = fmt.Fprintln(os.Stderr, warning)
	}

	// Validate opt-in ocfp-artifacts VM config.
	// Bastion-enabled proxy: a configured Flavor implies bastion provisioning.
	// internalCAConfigured is unconditionally true: the bloc CA is generated on
	// demand by bootstrap (vault.LoadOrGenerateBlocCA), so the validator never
	// has to refuse internal-ca mode for missing config.
	bastionEnabled := cfg.Bastion.Flavor != ""

	err = cfg.Artifacts.Validate(cfg.Provider, bastionEnabled, true)
	if err != nil {
		return fmt.Errorf("artifacts config: %w", err)
	}

	err = cfg.Bastion.Data.Validate()
	if err != nil {
		return fmt.Errorf("bastion data disk config: %w", err)
	}

	// Validate PVE credential configuration (Decision D2):
	// - Neither auth mode configured: error (cannot authenticate).
	// - Both auth modes configured: warn; token wins by convention.
	// - Exactly one auth mode configured: ok.
	if strings.EqualFold(cfg.Provider, "pve") {
		err := validatePVE(cfg)
		if err != nil {
			return err
		}
	}

	return nil
}

// validatePVE runs all PVE-specific validation steps: auth mode, VMID range,
// template seed network fields, and director/CF cloud-config CIDR pairing.
func validatePVE(cfg *Config) error {
	err := validatePVEAuth(cfg, os.Stderr)
	if err != nil {
		return err
	}

	err = validatePVEVMIDRange(cfg)
	if err != nil {
		return err
	}

	err = validateTemplateSeedNet(cfg)
	if err != nil {
		return err
	}

	err = ValidateSubnetRecords(cfg.Network.SubnetRecords)
	if err != nil {
		return err
	}

	// Validate that the director network CIDR and CF cloud-config CIDR
	// refer to the same network when both are present. A mismatch
	// re-triggers the Tailscale LAN route hazard on PVE blocs.
	// Either field absent means the operator has not applied both
	// overrides yet — skip validation rather than fail.
	directorCIDR := cfg.Network.CIDR
	if directorCIDR == "" {
		directorCIDR = cfg.Network.NetworkCIDR
	}

	if directorCIDR != "" && cfg.CFCloudConfigCIDR != "" {
		err := netvalidate.ValidateNetworkPairing(directorCIDR, cfg.CFCloudConfigCIDR)
		if err != nil {
			return fmt.Errorf("invalid configuration: %w", err)
		}
	}

	return nil
}

// validatePVEAuth checks PVE-specific credential configuration.
//
// Auth modes:
//   - API token auth: both auth_token and token_secret non-empty.
//   - User/password auth: both username and password non-empty.
//
// Rules (Decision D2):
//   - Neither mode configured → ErrPVEAuthRequired.
//   - Both modes configured → write warning to warnW; token wins at runtime (not an error).
//   - Exactly one mode configured → valid.
//
// warnW receives any diagnostic text; pass os.Stderr in production callers and
// a *bytes.Buffer in tests to avoid global stderr mutation.
func validatePVEAuth(cfg *Config, warnW io.Writer) error {
	apiTokenMode := cfg.AuthToken != "" && cfg.TokenSecret != ""
	userPassMode := cfg.Username != "" && cfg.Password != ""

	switch {
	case !apiTokenMode && !userPassMode:
		return ErrPVEAuthRequired

	case apiTokenMode && userPassMode:
		// Both auth modes set; API token wins at runtime per CPI auth-selection
		// logic. Log a warning so operators know the password credentials are
		// ignored. This is not an error because the config is functional.
		_, _ = fmt.Fprintf(warnW, "WARNING: pve config: both api token auth (auth_token+token_secret) and password auth (username+password) are configured; api token takes precedence — password credentials will be ignored\n")
	}

	return nil
}

// pveVMIDRangeMax is the maximum VMID PVE supports.
const pveVMIDRangeMax = 999999999

// The VMID range that a PVE bloc's director allocates from when the bloc
// sets none.
const (
	PVEVMIDDefaultStart = 100
	PVEVMIDDefaultEnd   = 5999
)

// validatePVEVMIDRange validates the VMID range configuration for PVE blocs.
//
// Rules (both fields are optional; zero means "use default"):
//   - Both zero: valid (defaults 100/5999 apply at CPI config time).
//   - VmidRangeStart < 0 or VmidRangeEnd < 0: invalid.
//   - Either field non-zero and start >= end: invalid.
//   - Either field > pveVMIDRangeMax: invalid.
//
// Only one auth-unrelated error sentinel is used so callers can errors.Is-check
// without parsing the message.
func validatePVEVMIDRange(cfg *Config) error {
	start := cfg.VmidRangeStart
	end := cfg.VmidRangeEnd

	// Both zero: defaults apply later; no error.
	if start == 0 && end == 0 {
		return nil
	}

	// Negative values are always invalid.
	if start < 0 || end < 0 {
		return ErrPVEVMIDRangeInvalid
	}

	// Upper-bound sanity: PVE rejects VMIDs above 999999999.
	if start > pveVMIDRangeMax || end > pveVMIDRangeMax {
		return ErrPVEVMIDRangeInvalid
	}

	// When either is non-zero, end must be strictly greater than start.
	// This catches: start=200, end=0 (end would default to 5999 < start if
	// start is intentionally high) — treated as invalid to force explicit config.
	if end <= start {
		return ErrPVEVMIDRangeInvalid
	}

	return nil
}

// validateTemplateSeedNet validates the template_seed_* fields for a PVE
// bloc.
//
// Rules (template_seed_ip empty is the zero value, meaning DHCP — today's
// behavior — and is always valid):
//   - template_seed_ip empty: template_seed_gateway, template_seed_dns, and
//     template_seed_searchdomain must also all be empty, else
//     ErrTemplateSeedIPRequired.
//   - template_seed_ip set: must parse as an IPv4 CIDR via netip.ParsePrefix.
//     For a prefix shorter than /31, it must also be a host address —
//     neither the network address nor the broadcast address of its own
//     prefix. /31 (RFC 3021: both addresses are valid hosts) and /32 (a
//     single-address, point-to-point assignment) have no distinct network
//     or broadcast address to reject, so that check is skipped for them.
//     Any violation is ErrTemplateSeedIPInvalid.
//   - template_seed_gateway is required when template_seed_ip is set, must
//     parse via netip.ParseAddr, must be contained in the template_seed_ip
//     prefix (the gateway-outside-mask hazard buildPVEIPConfig documents),
//     and must differ from template_seed_ip, else ErrTemplateSeedGatewayInvalid.
//     Note: for a bare /32, containment can only ever hold for the address
//     itself, which the distinctness check then rejects, so a /32 seed
//     address cannot yet express an off-link point-to-point gateway; that
//     is a known residual gap, not a rule this function enforces on purpose.
//   - Every template_seed_dns entry must parse via netip.ParseAddr, else
//     ErrTemplateSeedDNSInvalid.
func validateTemplateSeedNet(cfg *Config) error {
	if cfg.TemplateSeedIP == "" {
		if cfg.TemplateSeedGateway != "" || len(cfg.TemplateSeedDNS) > 0 || cfg.TemplateSeedSearchDomain != "" {
			return ErrTemplateSeedIPRequired
		}

		return nil
	}

	prefix, err := netip.ParsePrefix(cfg.TemplateSeedIP)
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("%w: %q", ErrTemplateSeedIPInvalid, cfg.TemplateSeedIP)
	}

	seedAddr := prefix.Addr()

	// /31 and /32 prefixes have no address excluded as "network" or
	// "broadcast": RFC 3021 makes both /31 addresses valid hosts, and a
	// /32 is a single host address with no room for either concept.
	if prefix.Bits() < 31 {
		masked := prefix.Masked()

		if seedAddr == masked.Addr() {
			return fmt.Errorf("%w: %q is the network address of its prefix", ErrTemplateSeedIPInvalid, cfg.TemplateSeedIP)
		}

		if seedAddr == lastAddrInPrefix(masked) {
			return fmt.Errorf("%w: %q is the broadcast address of its prefix", ErrTemplateSeedIPInvalid, cfg.TemplateSeedIP)
		}
	}

	if cfg.TemplateSeedGateway == "" {
		return fmt.Errorf("%w: template_seed_ip %q set without template_seed_gateway", ErrTemplateSeedGatewayInvalid, cfg.TemplateSeedIP)
	}

	gateway, err := netip.ParseAddr(cfg.TemplateSeedGateway)
	if err != nil {
		return fmt.Errorf("%w: %q", ErrTemplateSeedGatewayInvalid, cfg.TemplateSeedGateway)
	}

	if !prefix.Contains(gateway) {
		return fmt.Errorf("%w: %q is outside prefix %q", ErrTemplateSeedGatewayInvalid, cfg.TemplateSeedGateway, cfg.TemplateSeedIP)
	}

	if gateway == seedAddr {
		return fmt.Errorf("%w: %q equals template_seed_ip", ErrTemplateSeedGatewayInvalid, cfg.TemplateSeedGateway)
	}

	for _, dns := range cfg.TemplateSeedDNS {
		if _, err := netip.ParseAddr(dns); err != nil {
			return fmt.Errorf("%w: %q", ErrTemplateSeedDNSInvalid, dns)
		}
	}

	return nil
}

// lastAddrInPrefix returns the highest address in a masked IPv4 prefix (the
// broadcast address), used to reject it as a template seed host address.
func lastAddrInPrefix(masked netip.Prefix) netip.Addr {
	base := masked.Addr().As4()

	bits := masked.Bits()
	hostBits := 32 - bits

	// Set every host bit to 1 by OR-ing in the inverse of the network mask,
	// byte by byte, from the least significant end.
	for i := range hostBits {
		byteIdx := 3 - i/8
		bitIdx := uint(i % 8)
		base[byteIdx] |= 1 << bitIdx
	}

	return netip.AddrFrom4(base)
}

// GetLogDir returns the log directory path. Resolves under StateHome(),
// with a dual-read fallback to the pre-migration ~/.ocfp/logs directory
// when only that exists.
func GetLogDir() string {
	stateHome := StateHome()
	if stateHome == "" {
		return ""
	}

	newPath := filepath.Join(stateHome, "logs")
	legacyPath := filepath.Join(OcfpHome(), "logs")

	path, _ := ResolveExisting(newPath, legacyPath)

	return path
}

// GetSSHKeyPath returns the SSH key path for a bloc. The standard location
// resolves under DataHome(), with a dual-read fallback to the pre-migration
// ~/.ocfp/keys/<bloc>-bastion/id_rsa when only that exists. Failing both, a
// second, independent legacy location in ~/.ssh (predating even the
// ~/.ocfp layout) is checked.
func GetSSHKeyPath(blocName string, keypair string) string {
	dataHome := DataHome()
	if dataHome == "" {
		return ""
	}

	newPath := filepath.Join(dataHome, "keys", blocName+"-bastion", "id_rsa")
	legacyHomePath := filepath.Join(OcfpHome(), "keys", blocName+"-bastion", "id_rsa")

	resolvedPath, _ := ResolveExisting(newPath, legacyHomePath)

	_, err := os.Stat(resolvedPath)
	if err == nil {
		return resolvedPath
	}

	// Try legacy location in ~/.ssh
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	legacySSHPath := filepath.Join(home, ".ssh", fmt.Sprintf("%s-%s", blocName, keypair))

	_, err = os.Stat(legacySSHPath)
	if err == nil {
		return legacySSHPath
	}

	return ""
}

// LBService describes a desired load balancer and its backend targets.
type LBService struct {
	Protocol string   `json:"protocol,omitempty" mapstructure:"protocol" yaml:"protocol,omitempty"`
	Port     int      `json:"port,omitempty"     mapstructure:"port"     yaml:"port,omitempty"`
	Targets  []string `json:"targets,omitempty"  mapstructure:"targets"  yaml:"targets,omitempty"`
}

// PublicIPsConfig represents public IPs configuration.
type PublicIPsConfig struct {
	Ops       int `json:"ops,omitempty"        mapstructure:"ops"        yaml:"ops,omitempty"`
	Jumpbox   int `json:"jumpbox,omitempty"    mapstructure:"jumpbox"    yaml:"jumpbox,omitempty"`
	Router    int `json:"router,omitempty"     mapstructure:"router"     yaml:"router,omitempty"`
	CFSSH     int `json:"cf_ssh,omitempty"     mapstructure:"cf_ssh"     yaml:"cf_ssh,omitempty"`
	TCPRouter int `json:"tcp_router,omitempty" mapstructure:"tcp_router" yaml:"tcp_router,omitempty"`
}

// BucketConfig represents bucket configuration.
type BucketConfig struct {
	Name string `json:"name,omitempty" mapstructure:"name" yaml:"name,omitempty"`
}

func validateProvider(provider string) error {
	// Validate provider
	validProviders := []string{providerStackIT, "openstack", "aws", "azure", "gcp", "vmware", "pve"}
	providerValid := false

	for _, p := range validProviders {
		if strings.EqualFold(provider, p) {
			providerValid = true

			break
		}
	}

	if !providerValid {
		return ErrInvalidProvider(provider)
	}

	return nil
}
