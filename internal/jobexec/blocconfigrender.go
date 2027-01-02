package jobexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// BlocRenderFormat is the format of a BlocRender.
const BlocRenderFormat = 1

// BlocRender is a bloc's entry in its config file, written again from its
// parsed values. Masked names, as dotted keys, what YAML prints as masked,
// and LeftOut names the file's top-level settings that can apply to the bloc
// and are not in YAML.
type BlocRender struct {
	Format  int      `json:"format"`
	Bloc    string   `json:"bloc"`
	YAML    string   `json:"yaml"`
	Masked  []string `json:"masked"`
	LeftOut []string `json:"leftOut"`
}

// ErrBlocRenderTooLarge is returned for an entry whose render is over the
// cap. Its code is part of the wire contract.
var ErrBlocRenderTooLarge = errors.New("the bloc's entry is too large to render (BLOC_CONFIG_TOO_LARGE)")

// maxBlocRender bounds the encoded answer.
const maxBlocRender = 128 << 10

// masked stands for a value that is not shown.
const masked = "masked"

// RenderBlocDefinition renders bloc's entry from configFile, or from the
// host's config file when configFile is empty. A value is shown only under a
// key known to hold no secret.
func RenderBlocDefinition(configFile, bloc string) (BlocRender, error) {
	entry, leftOut, err := config.ReadBlocEntry(configFile, bloc)
	if err != nil {
		return BlocRender{}, fmt.Errorf("render the bloc definition: %w", err)
	}

	m := &renderMask{keys: []string{}}
	held := m.fields(shownKeys, entry, "")

	text, err := yaml.Marshal(held)
	if err != nil {
		return BlocRender{}, fmt.Errorf("render the bloc definition: %w", config.ErrBlocFileUnreadable)
	}

	slices.Sort(m.keys)

	out := BlocRender{Format: BlocRenderFormat, Bloc: bloc, YAML: string(text), Masked: m.keys, LeftOut: leftOut}

	b, err := json.Marshal(out)
	if err != nil || len(b) > maxBlocRender {
		return BlocRender{}, ErrBlocRenderTooLarge
	}

	return out, nil
}

// shownKey says what may be shown under a key: the value of a leaf, the
// named keys of a map or of each map in a list, and a single value that
// scalar accepts where a map is also allowed.
type shownKey struct {
	leaf   bool
	keys   map[string]*shownKey
	scalar func(any) bool
}

// renderMask masks an entry and notes what it masked.
type renderMask struct{ keys []string }

func (m *renderMask) hide(path string) any {
	m.keys = append(m.keys, path)

	return masked
}

func (m *renderMask) fields(k *shownKey, in map[string]any, path string) map[string]any {
	out := make(map[string]any, len(in))

	for _, name := range slices.Sorted(maps.Keys(in)) {
		at := name
		if path != "" {
			at = path + "." + name
		}

		child := k.keys[name]
		if child == nil {
			child = k.keys["*"]
		}

		out[name] = m.value(child, in[name], at)
	}

	return out
}

func (m *renderMask) value(k *shownKey, v any, path string) any {
	if v == nil {
		return nil
	}

	if k == nil {
		return m.hide(path)
	}

	switch held := v.(type) {
	case map[string]any:
		if k.leaf {
			return m.hide(path)
		}

		return m.fields(k, held, path)
	case []any:
		out := make([]any, len(held))
		for i, item := range held {
			out[i] = m.value(k, item, fmt.Sprintf("%s[%d]", path, i))
		}

		return out
	default:
		if (k.leaf && !holdsCredential(held)) || (k.scalar != nil && k.scalar(held)) {
			return held
		}

		return m.hide(path)
	}
}

var (
	urlUser = regexp.MustCompile(`://[^/?#\s]*@`)
	scpUser = regexp.MustCompile(`^[^@\s/]*:[^@\s]*@`)
)

// holdsCredential reports whether a value under a shown key still looks like
// it carries a credential: a URL with a user, password, query, or fragment,
// a user:password@ address, or a private key.
func holdsCredential(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}

	if strings.Contains(s, "PRIVATE KEY") {
		return true
	}

	if strings.Contains(s, "://") {
		return urlUser.MatchString(s) || strings.ContainsAny(s, "?#")
	}

	return scpUser.MatchString(s)
}

// shownKeys is every key of a bloc's entry whose value is not a secret. A
// key that is not here is masked, so a new setting stays hidden until it is
// added.
var shownKeys = shownTree(
	"config_schema name provider iaas region nodes type environment",
	"enable_shared_vpc host_project_id project_id org_id subscription_id tenant_id client_id auth_url username project_name domain_name",
	"service_account_key_path api_endpoint cpi_host pin_az_nodes verify_ssl api_ca_file",
	"iso_storage vm_storage disk_storage disk_storage_type stemcell_storage",
	"template_bridge template_seed_ip template_seed_gateway template_seed_dns template_seed_searchdomain",
	"bastion_ip vpc_cidr_block dns allowed_ingress_ips egress_ranges cf_cloud_config_cidr",
	"vmid_range_start vmid_range_end cf_max_in_flight secrets_backend ssh_key_storage_dir vault_inception_port",
	"network.{cloudEgress,id,name,cidr,networkCidr,network_cidr,subnetId,subnet_id,dns,dnsServers,dns_servers,subnetStrategy,subnetRecords,subnet_records}",
	"network.{availableIpStart,available_ip_start,availableIpEnd,available_ip_end,availableBandStart,available_band_start,availableBandEnd,available_band_end}",
	"network.{strategy,network_strategy,strategyPaths,strategy_paths} network.statics.mgmt.controlPlane",
	"network.bands.infra.{start,end} network.bands.mgmt.{start,end}",
	"network.subnets.{id,name,cidr,availabilityZone,type} subnets.{id,name,cidr,availabilityZone,type} azs.*.zone",
	"bastion.{flavor,instanceType,instance_type,image,os,osVersion,os_version,keypair,sshUser,ssh_user}",
	"bastion.{sshKeyStorageDir,ssh_key_storage_dir,sshKeyName,ssh_key_name,rootDiskSize,root_disk_size}",
	"bastion.{deploy,onLinkRoutes,on_link_routes,githubSshPort,github_ssh_port}",
	"bastion.data.{enabled,diskSizeGiB,storagePool,filesystem,mountpoint}",
	"bastion.genesis.{enabled,repo,branch,commit,versionPrefix} genesis.{enabled,repo,branch,commit,versionPrefix}",
	"bastion.git.user.{name,email} bastion.ocfpCli.{source,version} bastion.ocfp_cli.{source,version}",
	"bastion.tools.{enable,disable} bastion.cfPlugins.{enable,disable} bastion.snaps.{enable,disable} bastion.brews.{enable,disable}",
	"bastion.toolOverrides.*.{version,dest,mode,sudo,extract} bastion.cfPluginOverrides.*.{githubRepo,version,repo,repoUrl,force}",
	"bastion.snapOverrides.*.{channel,classic,devMode,dangerous} bastion.brewOverrides.*.{tap,cask,version}",
	"artifacts.{enabled,flavor,cpu,memory_mib,memoryMiB,template}",
	"artifacts.rustfs.{version,download_url,downloadURL,s3_port,s3Port,console_port,consolePort}",
	"artifacts.data.{disk_size_gib,diskSizeGiB,storage_pool,storagePool,filesystem,zfs_dataset,zfsDataset,mountpoint}",
	"artifacts.tls.{mode,common_name,commonName}",
	"deployments.url deployments.*.{mode,kit_repo,kit_branch}",
	"routers.{flavor,image,count,diskSize} cells.{flavor,image,count,diskSize}",
	"fqdns.base fqdns.mgmt.* fqdns.ocf.*",
	"lbs.*.{protocol,port,targets} buckets.name",
	"router_public_ips cf_ssh_public_ips jumpbox_public_ips tcp_router_public_ips public_ips.{ops,jumpbox,router,cf_ssh,tcp_router}",
	"default_instance_type default_disk_type",
	"blobstore.{enablePolicies,mode,endpoint,region,ca_cert,caCert,path_style,pathStyle}",
	"blobstore.boshBlobstore.{versioning,noncurrentDays} blobstore.cfBuildpacks.{versioning,noncurrentDays}",
	"blobstore.cfDroplets.{versioning,noncurrentDays} blobstore.cfAppPackages.{versioning,noncurrentDays}",
	"tailscale.{enabled,auth_key_vault_path,hostname,tags,accept_dns,accept_routes,ssh,exit_node,advertise_routes}",
	"cloudflare.{enabled,api_token_vault_path,zone,tunnel_name,origin,apps_domain,system_domain,ssh_hostname,ssh_origin,origin_server_name,origin_no_tls_verify}",
	"cloudflare.services.{hostname,service,no_tls_verify}",
	"acme.{enabled,accept_terms,directory} teardown.keep shield.agent_excluded_deployments ingress.provider",
)

// shownTree builds the tree of shownKeys from dotted keys separated by
// spaces, where {a,b} at the end stands for each of a and b.
func shownTree(lines ...string) *shownKey {
	root := &shownKey{keys: map[string]*shownKey{}}

	for _, line := range lines {
		for _, pattern := range strings.Fields(line) {
			prefix, list, braced := strings.Cut(pattern, "{")
			if !braced {
				root.add(pattern)

				continue
			}

			for _, last := range strings.Split(strings.TrimSuffix(list, "}"), ",") {
				root.add(prefix + last)
			}
		}
	}

	// A deployment may be given as its mode alone.
	root.keys["deployments"].keys["*"].scalar = func(v any) bool {
		return v == config.DeploymentModeDev || v == config.DeploymentModeRelease
	}

	return root
}

func (k *shownKey) add(path string) {
	for _, name := range strings.Split(path, ".") {
		if k.keys == nil {
			k.keys = map[string]*shownKey{}
		}

		if k.keys[name] == nil {
			k.keys[name] = &shownKey{}
		}

		k = k.keys[name]
	}

	k.leaf = true
}
