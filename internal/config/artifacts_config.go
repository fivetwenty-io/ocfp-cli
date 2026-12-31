// Package config handles OCFP CLI configuration file loading, validation, and bloc management.
package config

import (
	"errors"
	"fmt"
	"strings"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// TLS mode constants for the artifacts VM.
const (
	// ArtifactsTLSModeInternalCA issues certificates from the bloc internal CA.
	ArtifactsTLSModeInternalCA = "internal-ca"
	// ArtifactsTLSModeSelfSigned generates a self-signed certificate on the VM.
	ArtifactsTLSModeSelfSigned = "self-signed"
	// ArtifactsTLSModeDisabled skips TLS entirely (not recommended for production).
	ArtifactsTLSModeDisabled = "disabled"
)

// Filesystem constants for the artifacts data disk.
const (
	// ArtifactsFilesystemExt4 formats the data disk as ext4 (the default).
	ArtifactsFilesystemExt4 = "ext4"
	// ArtifactsFilesystemXFS formats the data disk as XFS.
	ArtifactsFilesystemXFS = "xfs"
	// ArtifactsFilesystemZFS creates a ZFS pool + dataset on the data disk.
	// Avoid when the PVE storage pool is itself ZFS-backed (ZFS-on-ZFS).
	ArtifactsFilesystemZFS = "zfs"
)

// Sentinel errors for ArtifactsConfig validation.
var (
	// ErrArtifactsRequiresPVE is returned when artifacts is enabled on a non-PVE provider.
	ErrArtifactsRequiresPVE = errors.New("artifacts VM requires provider=pve, aws, or gcp")

	// ErrArtifactsRequiresBastion is returned when artifacts is enabled but bastion is disabled.
	ErrArtifactsRequiresBastion = errors.New("artifacts VM requires bastion to be enabled")

	// ErrArtifactsTLSInternalCARequiresCA is returned when tls.mode=internal-ca but no CA is configured.
	ErrArtifactsTLSInternalCARequiresCA = errors.New("artifacts tls.mode=internal-ca requires an internal CA to be configured")

	// ErrArtifactsInvalidDiskSize is returned when data.disk_size_gib is not positive.
	ErrArtifactsInvalidDiskSize = errors.New("artifacts data.disk_size_gib must be greater than zero")

	// ErrArtifactsInvalidTLSMode is returned for an unrecognized tls.mode value.
	ErrArtifactsInvalidTLSMode = errors.New("artifacts tls.mode must be 'internal-ca', 'self-signed', or 'disabled'")

	// ErrArtifactsInvalidFilesystem is returned for an unrecognized data.filesystem value.
	ErrArtifactsInvalidFilesystem = errors.New("artifacts data.filesystem must be 'ext4', 'xfs', or 'zfs'")
)

// rustfsDefaultDownloadURLTemplate is the template for the RustFS binary download URL.
// The literal {version} placeholder is replaced by ResolvedDownloadURL.
const rustfsDefaultDownloadURLTemplate = "https://dl.rustfs.com/artifacts/rustfs/release/rustfs-linux-x86_64-musl-v{version}.zip"

// RustfsConfig holds version and connectivity settings for the RustFS S3 server.
type RustfsConfig struct {
	// Version is the RustFS release to install (e.g., "1.0.0-beta.3").
	Version string `json:"version,omitempty" mapstructure:"version" yaml:"version,omitempty"`

	// DownloadURL overrides the default download location. When empty,
	// ResolvedDownloadURL builds the URL from Version.
	DownloadURL string `json:"download_url,omitempty" mapstructure:"download_url" yaml:"download_url,omitempty"`

	// S3Port is the port RustFS listens on for S3 API requests. Defaults to 9000.
	S3Port int `json:"s3_port,omitempty" mapstructure:"s3_port" yaml:"s3_port,omitempty"`

	// ConsolePort is the port RustFS listens on for the web console. Defaults to 9001.
	ConsolePort int `json:"console_port,omitempty" mapstructure:"console_port" yaml:"console_port,omitempty"`

	// AccessKey is the S3 access key credential for RustFS.
	AccessKey string `json:"access_key,omitempty" mapstructure:"access_key" yaml:"access_key,omitempty"`

	// SecretKey is the S3 secret key credential for RustFS.
	SecretKey string `json:"secret_key,omitempty" mapstructure:"secret_key" yaml:"secret_key,omitempty"` // #nosec -- field name is descriptive, not a hardcoded secret
}

// ArtifactsDataConfig controls the data disk attached to the artifacts VM.
type ArtifactsDataConfig struct {
	// DiskSizeGiB is the size in gibibytes of the data disk. Defaults to 500.
	DiskSizeGiB int `json:"disk_size_gib,omitempty" mapstructure:"disk_size_gib" yaml:"disk_size_gib,omitempty"`

	// StoragePool is the Proxmox storage pool used for the data disk. Defaults to "local-zfs".
	StoragePool string `json:"storage_pool,omitempty" mapstructure:"storage_pool" yaml:"storage_pool,omitempty"`

	// Filesystem selects how the data disk is formatted inside the VM:
	// "ext4" (default), "xfs", or "zfs". Prefer ext4/xfs when the PVE storage
	// pool is already ZFS-backed — nesting ZFS inside a ZFS zvol wastes memory
	// (two ARCs) and write amplification for no benefit.
	Filesystem string `json:"filesystem,omitempty" mapstructure:"filesystem" yaml:"filesystem,omitempty"`

	// ZFSDataset overrides the ZFS dataset path (filesystem=zfs only). When
	// empty, ResolvedDataset returns "rpool/<bloc-name>".
	ZFSDataset string `json:"zfs_dataset,omitempty" mapstructure:"zfs_dataset" yaml:"zfs_dataset,omitempty"`

	// Mountpoint is the filesystem path where the ZFS dataset is mounted. Defaults to "/data".
	Mountpoint string `json:"mountpoint,omitempty" mapstructure:"mountpoint" yaml:"mountpoint,omitempty"`
}

// ArtifactsTLSConfig controls TLS certificate provisioning on the artifacts VM.
type ArtifactsTLSConfig struct {
	// Mode selects the certificate source. Valid values are "internal-ca",
	// "self-signed", and "disabled". Defaults to "internal-ca".
	Mode string `json:"mode,omitempty" mapstructure:"mode" yaml:"mode,omitempty"`

	// CommonName overrides the TLS certificate common name. When empty the
	// cloud-init template derives a name from the bloc and VM hostname.
	CommonName string `json:"common_name,omitempty" mapstructure:"common_name" yaml:"common_name,omitempty"`
}

// ArtifactsConfig is an opt-in feature that provisions an ocfp-artifacts VM
// running RustFS (an S3-compatible server) on a ZFS data disk. Only supported
// on the PVE provider and requires a bastion VM.
type ArtifactsConfig struct {
	// Enabled controls whether the artifacts VM is provisioned.
	Enabled bool `json:"enabled,omitempty" mapstructure:"enabled" yaml:"enabled,omitempty"`

	// Flavor is the VM flavor (CPU/RAM profile) for the artifacts VM.
	// Defaults to "artifacts".
	Flavor string `json:"flavor,omitempty" mapstructure:"flavor" yaml:"flavor,omitempty"`

	// CPU overrides the flavor's vCPU count for the artifacts VM. Zero (the
	// default) leaves the flavor preset value unchanged.
	CPU int `json:"cpu,omitempty" mapstructure:"cpu" yaml:"cpu,omitempty"`

	// MemoryMiB overrides the flavor's RAM (in MiB) for the artifacts VM.
	// Zero (the default) leaves the flavor preset value unchanged. The PVE
	// "artifacts" preset defaults to 4096 MiB (4 GiB).
	MemoryMiB int `json:"memory_mib,omitempty" mapstructure:"memory_mib" yaml:"memory_mib,omitempty"`

	// Template is the cloud-init image template name used to create the VM.
	// Defaults to "ubuntu-resolute-template", which the PVE template catalog
	// knows how to build, so a bloc that accepts the default gets the image
	// provisioned for it rather than failing at image resolution.
	Template string `json:"template,omitempty" mapstructure:"template" yaml:"template,omitempty"`

	// Rustfs holds RustFS version and port configuration.
	Rustfs RustfsConfig `json:"rustfs,omitempty" mapstructure:"rustfs" yaml:"rustfs,omitempty"`

	// Data holds ZFS data disk configuration.
	Data ArtifactsDataConfig `json:"data,omitempty" mapstructure:"data" yaml:"data,omitempty"`

	// TLS holds TLS certificate configuration.
	TLS ArtifactsTLSConfig `json:"tls,omitempty" mapstructure:"tls" yaml:"tls,omitempty"`
}

// Defaults applies default values to any field that has not been set.
// Call this during config loading before validation.
func (a *ArtifactsConfig) Defaults() {
	if a.Flavor == "" {
		a.Flavor = "artifacts"
	}

	if a.Template == "" {
		a.Template = "ubuntu-resolute-template"
	}

	if a.Rustfs.Version == "" {
		// beta.7+ required: beta.3 has a broken S3 multipart implementation
		// (CreateMultipartUpload/UploadPart → NoSuchUpload 404) that fails large
		// blob uploads — blocks BOSH from storing CF release blobs and breaks
		// `cf push` (cloud_controller droplet/package multipart). beta.4-6
		// hardened multipart; beta.7 is the validated baseline.
		a.Rustfs.Version = "1.0.0-beta.7"
	}

	if a.Rustfs.S3Port == 0 {
		a.Rustfs.S3Port = 9000
	}

	if a.Rustfs.ConsolePort == 0 {
		a.Rustfs.ConsolePort = 9001
	}

	if a.Data.DiskSizeGiB == 0 {
		a.Data.DiskSizeGiB = 500
	}

	if a.Data.StoragePool == "" {
		a.Data.StoragePool = "local-zfs"
	}

	if a.Data.Filesystem == "" {
		a.Data.Filesystem = ArtifactsFilesystemExt4
	}

	if a.Data.Mountpoint == "" {
		a.Data.Mountpoint = "/data"
	}

	if a.TLS.Mode == "" {
		// Default to internal-ca: the bloc CA is minted on demand at bootstrap
		// (LoadOrGenerateBlocCA), so opting into artifacts just works without
		// any operator setup. The inception-vault preflight auto-starts vault
		// when it isn't already reachable. Operators without vault access can
		// still opt out explicitly with tls.mode: self-signed. (RustFS
		// terminates TLS natively.)
		a.TLS.Mode = ArtifactsTLSModeInternalCA
	}
}

// ResolvedFilesystem returns the normalized data-disk filesystem, defaulting
// to ext4 when unset. Callers should use this instead of Data.Filesystem so
// configs built without Defaults() still resolve consistently.
func (a *ArtifactsConfig) ResolvedFilesystem() string {
	fs := strings.ToLower(strings.TrimSpace(a.Data.Filesystem))
	if fs == "" {
		return ArtifactsFilesystemExt4
	}

	return fs
}

// ResolvedDataset returns the ZFS dataset path to use (filesystem=zfs only).
// When Data.ZFSDataset is set it is returned as-is; otherwise
// "rpool/<blocName>" is returned.
func (a *ArtifactsConfig) ResolvedDataset(blocName string) string {
	if a.Data.ZFSDataset != "" {
		return a.Data.ZFSDataset
	}

	return "rpool/" + blocName
}

// ResolvedDownloadURL returns the RustFS download URL. When Rustfs.DownloadURL
// is set it is returned as-is; otherwise the default template URL is returned
// with {version} replaced by Rustfs.Version.
func (a *ArtifactsConfig) ResolvedDownloadURL() string {
	if a.Rustfs.DownloadURL != "" {
		return a.Rustfs.DownloadURL
	}

	return strings.ReplaceAll(rustfsDefaultDownloadURLTemplate, "{version}", a.Rustfs.Version)
}

// Validate checks that the artifacts configuration is consistent and complete.
//
// provider must be the resolved provider string (e.g., "pve").
// bastionEnabled must be true when bastion.enabled is set in the parent config.
// internalCAConfigured must be true when an internal CA can be sourced for the
// bloc. The parent Config.Validate passes true unconditionally because the CA
// is generated on demand from vault at bootstrap time.
func (a *ArtifactsConfig) Validate(provider string, bastionEnabled bool, internalCAConfigured bool) error {
	if !a.Enabled {
		return nil
	}

	if p := strings.ToLower(strings.TrimSpace(provider)); p != "pve" && p != "aws" && p != "gcp" {
		return fmt.Errorf("%w: got %q", ErrArtifactsRequiresPVE, provider)
	}

	if err := a.validateCloudSizing(provider); err != nil {
		return err
	}

	if !bastionEnabled {
		return ErrArtifactsRequiresBastion
	}

	if a.Data.DiskSizeGiB <= 0 {
		return fmt.Errorf("%w: got %d", ErrArtifactsInvalidDiskSize, a.Data.DiskSizeGiB)
	}

	switch a.ResolvedFilesystem() {
	case ArtifactsFilesystemExt4, ArtifactsFilesystemXFS, ArtifactsFilesystemZFS:
		// valid
	default:
		return fmt.Errorf("%w: got %q", ErrArtifactsInvalidFilesystem, a.Data.Filesystem)
	}

	mode := strings.ToLower(strings.TrimSpace(a.TLS.Mode))
	switch mode {
	case ArtifactsTLSModeInternalCA:
		if !internalCAConfigured {
			return ErrArtifactsTLSInternalCARequiresCA
		}
	case ArtifactsTLSModeSelfSigned, ArtifactsTLSModeDisabled:
		// valid, no additional check required
	default:
		return fmt.Errorf("%w: got %q", ErrArtifactsInvalidTLSMode, a.TLS.Mode)
	}

	return nil
}

// rawArtifactsRustfs holds snake_case + camelCase aliases for the rustfs sub-section.
type rawArtifactsRustfs struct {
	Version       string `yaml:"version,omitempty"`
	DownloadURL   string `yaml:"download_url,omitempty"`
	DownloadURLCC string `yaml:"downloadURL,omitempty"`
	S3Port        int    `yaml:"s3_port,omitempty"`
	S3PortCC      int    `yaml:"s3Port,omitempty"`
	ConsolePort   int    `yaml:"console_port,omitempty"`
	ConsolePortCC int    `yaml:"consolePort,omitempty"`
	AccessKey     string `yaml:"access_key,omitempty"`
	AccessKeyCC   string `yaml:"accessKey,omitempty"`
	SecretKey     string `yaml:"secret_key,omitempty"`
	SecretKeyCC   string `yaml:"secretKey,omitempty"`
}

// rawArtifactsData holds snake_case + camelCase aliases for the data sub-section.
type rawArtifactsData struct {
	DiskSizeGiB   int    `yaml:"disk_size_gib,omitempty"`
	DiskSizeGiBCC int    `yaml:"diskSizeGiB,omitempty"`
	StoragePool   string `yaml:"storage_pool,omitempty"`
	StoragePoolCC string `yaml:"storagePool,omitempty"`
	Filesystem    string `yaml:"filesystem,omitempty"`
	ZFSDataset    string `yaml:"zfs_dataset,omitempty"`
	ZFSDatasetCC  string `yaml:"zfsDataset,omitempty"`
	Mountpoint    string `yaml:"mountpoint,omitempty"`
}

// rawArtifactsTLS holds snake_case + camelCase aliases for the tls sub-section.
type rawArtifactsTLS struct {
	Mode         string `yaml:"mode,omitempty"`
	CommonName   string `yaml:"common_name,omitempty"`
	CommonNameCC string `yaml:"commonName,omitempty"`
}

// rawArtifacts is the intermediate form used by UnmarshalYAML.
type rawArtifacts struct {
	Enabled     bool               `yaml:"enabled,omitempty"`
	Flavor      string             `yaml:"flavor,omitempty"`
	CPU         int                `yaml:"cpu,omitempty"`
	MemoryMiB   int                `yaml:"memory_mib,omitempty"`
	MemoryMiBCC int                `yaml:"memoryMiB,omitempty"`
	Template    string             `yaml:"template,omitempty"`
	Rustfs      rawArtifactsRustfs `yaml:"rustfs,omitempty"`
	Data        rawArtifactsData   `yaml:"data,omitempty"`
	TLS         rawArtifactsTLS    `yaml:"tls,omitempty"`
}

// mapRawRustfs converts the raw rustfs aliases into a RustfsConfig.
func mapRawRustfs(r rawArtifactsRustfs) RustfsConfig {
	out := RustfsConfig{
		Version:     r.Version,
		DownloadURL: firstSetString(r.DownloadURL, r.DownloadURLCC),
		AccessKey:   firstSetString(r.AccessKey, r.AccessKeyCC),
		SecretKey:   firstSetString(r.SecretKey, r.SecretKeyCC),
	}

	if r.S3Port != 0 {
		out.S3Port = r.S3Port
	} else if r.S3PortCC != 0 {
		out.S3Port = r.S3PortCC
	}

	if r.ConsolePort != 0 {
		out.ConsolePort = r.ConsolePort
	} else if r.ConsolePortCC != 0 {
		out.ConsolePort = r.ConsolePortCC
	}

	return out
}

// mapRawData converts the raw data aliases into an ArtifactsDataConfig.
func mapRawData(r rawArtifactsData) ArtifactsDataConfig {
	out := ArtifactsDataConfig{
		StoragePool: firstSetString(r.StoragePool, r.StoragePoolCC),
		Filesystem:  r.Filesystem,
		ZFSDataset:  firstSetString(r.ZFSDataset, r.ZFSDatasetCC),
		Mountpoint:  r.Mountpoint,
	}

	if r.DiskSizeGiB != 0 {
		out.DiskSizeGiB = r.DiskSizeGiB
	} else if r.DiskSizeGiBCC != 0 {
		out.DiskSizeGiB = r.DiskSizeGiBCC
	}

	return out
}

// UnmarshalYAML accepts both snake_case and camelCase keys for ArtifactsConfig
// fields, mirroring the BlobstoreConfig pattern. Aliases handled:
// download_url/downloadURL, s3_port/s3Port, console_port/consolePort,
// disk_size_gib/diskSizeGiB, storage_pool/storagePool, zfs_dataset/zfsDataset,
// common_name/commonName.
func (a *ArtifactsConfig) UnmarshalYAML(data []byte) error {
	var raw rawArtifacts

	err := yaml.Unmarshal(data, &raw)
	if err != nil {
		return yaml.In("artifacts config", err)
	}

	a.Enabled = raw.Enabled
	a.Flavor = raw.Flavor
	a.CPU = raw.CPU

	switch {
	case raw.MemoryMiB != 0:
		a.MemoryMiB = raw.MemoryMiB
	case raw.MemoryMiBCC != 0:
		a.MemoryMiB = raw.MemoryMiBCC
	}

	a.Template = raw.Template
	a.Rustfs = mapRawRustfs(raw.Rustfs)
	a.Data = mapRawData(raw.Data)
	a.TLS = ArtifactsTLSConfig{
		Mode:       raw.TLS.Mode,
		CommonName: firstSetString(raw.TLS.CommonName, raw.TLS.CommonNameCC),
	}

	return nil
}

// CloudDefaults resolves native cloud resources before generic PVE defaults.
// Images remain operator-selected because AMI IDs are region-specific.
func (a *ArtifactsConfig) CloudDefaults(provider, image string) {
	p := strings.ToLower(provider)
	if p != "aws" && p != "gcp" {
		return
	}

	if a.Template == "" {
		a.Template = image
	}

	if a.Flavor == "" {
		if p == "aws" {
			a.Flavor = "t3.medium"
		} else {
			a.Flavor = "e2-medium"
		}
	}

	if a.Data.StoragePool == "" {
		if p == "aws" {
			a.Data.StoragePool = "gp3"
		} else {
			a.Data.StoragePool = "pd-balanced"
		}
	}
}

func (a *ArtifactsConfig) validateCloudSizing(provider string) error {
	if p := strings.ToLower(strings.TrimSpace(provider)); p == "aws" || p == "gcp" {
		if strings.TrimSpace(a.Template) == "" || strings.HasSuffix(a.Template, "-template") {
			return fmt.Errorf("artifacts on %s requires a native cloud image in artifacts.template or bastion.image", p)
		}

		if a.CPU != 0 || a.MemoryMiB != 0 {
			return fmt.Errorf("artifacts on %s uses artifacts.flavor for sizing; cpu and memory_mib overrides are PVE-only", p)
		}
	}

	return nil
}
