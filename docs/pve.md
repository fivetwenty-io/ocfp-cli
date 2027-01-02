# Bootstrapping a Bastion on Proxmox VE

This guide walks through provisioning an OCFP bastion VM on a Proxmox VE (PVE) host using `ocfp bootstrap --bastion`.

## Overview

The OCFP CLI provisions a bastion VM directly against the PVE API using the `pve` provider in `src/clis/ocfp/internal/cpi/pve/`. The bastion is a long-lived Ubuntu VM that hosts the Genesis toolchain, BOSH/CF/Vault clients, and OCFP CLI itself — the operator SSHes into it to drive subsequent deployments.

```mermaid
flowchart LR
    Op[Operator] -->|ocfp bootstrap --bastion| CLI[ocfp CLI]
    CLI -->|PVE API + API token| PVE[Proxmox VE host]
    PVE -->|clone template| Bastion[Bastion VM]
    Op -->|ocfp init bastion| Bastion
    Bastion -.->|cloud-init authorized_keys| Op
```

## Prerequisites

### 1. Proxmox VE host

- PVE 8.x or 9.x cluster (single-node is fine).
- Reachable on its API port (default 8006) from the operator workstation.
- A working Linux bridge (e.g. `vmbr0`) attached to the network the bastion should live on.
- Datacenter firewall enabled: **Datacenter → Firewall → Options → Firewall: Yes**. Required for OCFP's security-group bootstrap step. Skip only if you disable the `--security-groups` phase explicitly.

### 2. PVE API token

API token auth is preferred over username/password. Create one in the PVE UI:

**Datacenter → Permissions → API Tokens → Add**

- User: `root@pam` (or a dedicated user with `PVEVMAdmin` + `PVEDatastoreAdmin` + `PVESDNAdmin`)
- Token ID: e.g. `ocfp-bootstrap`
- Privilege Separation: unchecked (simpler) or scoped via ACL if separated
- Copy the resulting **token ID** (`user@realm!token-name`) and **secret UUID** — the secret is shown once.

Smoke-test the token from your workstation:

```bash
curl -k \
  -H 'Authorization: PVEAPIToken=USER@REALM!TOKEN-ID=SECRET-UUID' \
  https://pve.example.internal:8006/api2/json/version
```

A `{"data":{"version":"...","release":"..."}}` payload confirms the token works.

### 3. Cloud-init Ubuntu template

OCFP's bastion provisioner clones a template VM. When the configured template
is missing on the cluster, OCFP **auto-provisions** it from the catalog at
[`internal/cpi/pve/templates.go`](../src/clis/ocfp/internal/cpi/pve/templates.go):
the PVE node downloads the cloud image directly from
`cloud-images.ubuntu.com` into ISO storage, creates a VM with
`import-from=<volid>` disk syntax, and converts it to a template. VMIDs are
allocated from the 9000+ range via `/cluster/nextid`. No `qm` invocations on
the PVE host required.

Supported catalog names (case-sensitive — set `bastion.image` to one of
these to opt into auto-provisioning):

- `ubuntu-noble-template` — Ubuntu 24.04 LTS, vanilla (artifacts/jumpbox/etc.)
- `ubuntu-noble-bastion-template` — Ubuntu 24.04 LTS with OCFP firstboot + watchdog units pre-baked (required for tailscale-enabled bastions; see [`docs/init/bastion-tailscale.md`](init/bastion-tailscale.md))

The `*-bastion-template` variant takes an extra ~3 minutes on first build per cluster: OCFP boots the cloned image with seed credentials, drives the serial console via PVE's termproxy WebSocket to install `jq` + `qemu-guest-agent`, writes the firstboot + watchdog systemd units, removes the SSH host keys the seed boot generated so that no two bastions share them, then converts to a template. Subsequent bastion bootstraps clone in ~30s. The flow is API-only — no SSH to the PVE host, no snippet upload (PVE 9.x rejects `content=snippets` on `/storage/<pool>/upload`).

Per-VM tailscale config is delivered via SMBIOS Type 1 string slots (auth key in `system-serial-number`, JSON config in `system-sku-number`, role discriminator in `system-family`). The firstboot script reads these via `dmidecode` and runs `tailscale up`. SMBIOS is the only PVE-API-accessible per-VM payload mechanism that works on PVE 9.x.

The provider config needs `iso_storage` set (it always does for cloud image downloads — see §4) and `default_storage` pointing at a pool that accepts
VM disks (e.g. `local-lvm`, `local-zfs`). When both are set, auto-provision
runs on first use and is idempotent on subsequent runs.

**Manual fallback.** For images not in the catalog, or to disable
auto-provision, create the template by hand. SSH to the PVE host as root:

```bash
cd /var/lib/vz/template/iso
wget -O noble-amd64.img https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img

TEMPLATE_VMID=9000
TEMPLATE_NAME=ubuntu-noble-template
TARGET_STORAGE=data    # adjust to match your storage pool

qm create "$TEMPLATE_VMID" \
  --name "$TEMPLATE_NAME" \
  --memory 2048 --cores 2 \
  --net0 virtio,bridge=vmbr0 \
  --serial0 socket --vga serial0 \
  --agent enabled=1

qm importdisk "$TEMPLATE_VMID" noble-amd64.img "$TARGET_STORAGE"
qm set "$TEMPLATE_VMID" --scsihw virtio-scsi-pci --scsi0 "$TARGET_STORAGE":vm-"$TEMPLATE_VMID"-disk-0
qm set "$TEMPLATE_VMID" --ide2 "$TARGET_STORAGE":cloudinit
qm set "$TEMPLATE_VMID" --boot c --bootdisk scsi0
qm template "$TEMPLATE_VMID"
```

Reference: the `bosh-proxmox-cpi-release` project at `~/w/proxmox/bosh-proxmox-cpi-release/` is a working Go BOSH CPI for Proxmox; its test manifest `manifests/vars.yml` is the source of truth for known-good PVE settings.

### 4. `proxmox-apiclient-go` v3.9.2 or newer

OCFP depends on `github.com/fivetwenty-io/proxmox-apiclient-go/v3 v3.9.2`. The client was published as `pve-apiclient-go` through v3.3.1 and renamed at v3.4.0; GitHub redirects the old repo, but the module path inside `go.mod` changed with it, so the old path resolves no higher than v3.3.1. Anything still importing `github.com/fivetwenty-io/pve-apiclient-go/v3` is pinned to that ceiling and must switch paths to move forward. Local upstream is at `~/w/proxmox/proxmox-apiclient-go`.

Pin or replace:

```bash
cd ~/w/fivetwenty/studios/ocfp/src/clis/ocfp

# Standard pin (recommended)
go get github.com/fivetwenty-io/proxmox-apiclient-go/v3@v3.11.0
go mod tidy

# OR local replace (use unreleased fixes from HEAD)
go mod edit -replace github.com/fivetwenty-io/proxmox-apiclient-go/v3=$HOME/w/proxmox/proxmox-apiclient-go
go mod tidy
```

### 5. Build the ocfp CLI

```bash
cd ~/w/fivetwenty/studios/ocfp/src/clis/ocfp
make build
# Produces build/ocfp-darwin-arm64 and build/ocfp-linux-amd64
```

The bastion does not need the linux build. By default `init bastion` downloads the GitHub release that matches the operator's `ocfp` version, or the latest release when the operator runs a dev build. Set `OCFP_CLI_SOURCE=local` to upload `build/ocfp-linux-amd64` instead while working on the CLI. See [docs/init/bastion.md](init/bastion.md#ocfp-cli-on-the-bastion) for the config file form and the version pin.

## Bloc configuration

OCFP reads a bloc config from `~/.config/ocfp/<file>.yml` (or `--config <path>`). A minimal bloc that targets PVE with API-token auth and bridge networking:

```yaml
--- # OCFP Config — Proxmox VE example
debug: true
verbose: false

blocs:
  EXAMPLE-pve-bloc:
    provider: pve
    region: pve                        # PVE node name
    nodes: [pve]                       # cluster nodes for multi-AZ (single-node: one entry)

    # --- Connection -----------------------------------------------------
    api_endpoint: https://pve.example.internal:8006
    # PVE token format in the header is PVEAPIToken=USER@REALM!TOKEN-ID=SECRET-UUID
    # Split the two halves into these two fields:
    auth_token:   "REDACTED@REALM!REDACTED-TOKEN-ID"     # token ID only (no =UUID)
    token_secret: "REDACTED-TOKEN-SECRET-UUID"           # secret UUID only
    verify_ssl:   false                                  # skip TLS verification for self-signed PVE certs

    # --- Networking (bridge mode) --------------------------------------
    network:
      name: vmbr0                      # Linux bridge already present on the PVE host
      network_cidr: 192.168.1.0/24     # informational; bridge mode is flat

    # --- Bastion VM ----------------------------------------------------
    bastion:
      flavor: bastion                  # preset: 2 vCPU / 4 GB / 50 GB disk
      image: ubuntu-noble-template     # PVE template name OR VMID (e.g. 9000)
      ssh_user: ubuntu                 # default cloud-image user
      genesis:
        enabled: true                  # install Genesis toolchain during init bastion
      keys:                            # extra SSH public keys appended to authorized_keys
        operator-a: "github.com/operator-a"
        operator-b: "github.com/operator-b"

    # --- Genesis deployments source -----------------------------------
    deployments:
      url: git@github.com:example-org/example-ocfp-deployments

    # --- DNS / FQDNs ---------------------------------------------------
    fqdns:
      base: example.pve.ocfp.example.io
      mgmt:
        shield: shield.util.example.pve.ocfp.example.io
      ocf:
        apps:    apps.example.pve.ocfp.example.io
        stratos: console.example.pve.ocfp.example.io
        system:  system.example.pve.ocfp.example.io

    # --- Network ACLs --------------------------------------------------
    allowed_ingress_ips:
      - 192.168.1.0/24                 # PVE internal subnet (intra-cluster)
      - 203.0.113.10                   # office static
      - 198.51.100.0/24                # remote lab range
```

> **Do not commit real credentials.** Use redacted placeholders in the repo and inject the live values via Vault, environment variables, or local-only files outside version control. The `auth_token` and `token_secret` fields above are PVE-specific and never apply to other providers.

### Field reference

| Field | Required | Notes |
|-------|----------|-------|
| `provider` | yes | Must be `pve`. |
| `region` | yes | PVE node name (matches `pvesh get /nodes`). |
| `nodes` | optional | List of cluster nodes for multi-AZ; defaults to `[region]`. |
| `api_endpoint` | yes | Full URL including scheme and port (`https://host:8006`). |
| `cpi_host` | optional | Host that the PVE CPI vault record carries, given as a bare hostname or IP (a URL is reduced to its host). Set it when `api_endpoint` is a name the directors cannot resolve, such as a MagicDNS name. The CPI port still comes from `api_endpoint`, and an empty value uses the `api_endpoint` host. With `verify_ssl: true`, a certificate issued for the `api_endpoint` name will not match an IP given here. |
| `pin_az_nodes` | optional | Controls whether each availability zone is pinned to the Proxmox node that backs it, so the CPI places that zone's VMs on that node. The default is true, which pins every zone. Set it to false when the VMs should be free to land on any node. With false, vault populate writes an empty pin for each zone, and that clears any pin already in vault the next time populate runs. |
| `auth_token` + `token_secret` | one of two auth modes | Token ID is `user@realm!token-name`; secret is the UUID. |
| `username` + `password` | alternative auth mode | Mutually exclusive with API token. Token preferred. |
| `verify_ssl` | optional | Defaults to `false` (skip TLS verification — safe for self-signed PVE certs). Set `true` only when the PVE host presents a certificate that chains to a trusted CA, or to the one in `api_ca_file`, and the hostname in `api_endpoint` matches the cert SAN. Requires `proxmox-apiclient-go >= v3.1.1` (released as `pve-apiclient-go` at that version). |
| `api_ca_file` | optional | An absolute path to a PEM file with the CA that signed the certificate of the PVE API, such as the cluster's own CA. It counts only with `verify_ssl: true`. See [Trusting Proxmox's own CA](#trusting-proxmoxs-own-ca). |
| `network.name` | yes | Existing Linux bridge (bridge mode) or VNet (SDN mode). |
| `network.network_cidr` | optional | CIDR of the bridge subnet. Informational in bridge mode. |
| `network.subnet_records` | optional | Allowed values are `parent` and `per_subnet`, and an empty value means `parent`. Any other value is a config error. The setting controls the `cidr`, `cidr_block`, and `gateway` that vault populate writes on each subnet record. See [Per-subnet gateways](#per-subnet-gateways). |
| `bastion.flavor` | yes | One of `small`, `medium`, `large`, `xlarge`, `bastion`, `bosh`. |
| `bastion.image` | yes | PVE template name or VMID. Must exist before bootstrap runs. |
| `bastion.ssh_user` | optional | Defaults to `ubuntu`. |
| `bastion.keys` | optional | Extra public keys merged into authorized_keys via cloud-init. |

### Per-subnet gateways

By default (`network.subnet_records: parent`), vault populate writes the parent network CIDR and gateway on every subnet record. That is correct when the subnets are carves of one flat network, such as one SDN vnet, because there is only one gateway and Genesis merges the identical records into a single BOSH subnet.

Some blocs instead give each subnet its own gateway at the base address plus one, for example 10.254.20.1 for 10.254.20.0/22. For those blocs, set `network.subnet_records: per_subnet`. Each record then carries its own CIDR and its own base-plus-one gateway, and the `dns` fallback uses that gateway. The reserved-IP bands are derived from each subnet's own CIDR in both modes, so they do not change.

Populate applies this setting on every pass, so a bloc that needs `per_subnet` and does not set it has its per-subnet records overwritten with the parent CIDR each time. Populate has no PVE client to inspect the SDN, so it cannot detect the layout on its own.

### Trusting Proxmox's own CA

A Proxmox cluster signs the certificates of its nodes with a CA of its own, which no system trusts by default. With `verify_ssl: true`, we can name that CA in `api_ca_file` instead of adding it to the system's trust store. On a PVE node the CA's certificate is `/etc/pve/pve-root-ca.pem`. Copy that file and nothing else, because the CA's key must stay on the cluster.

```yaml
api_endpoint: https://pve1.example.test:8006
verify_ssl: true
api_ca_file: /etc/ocfp/pve-root-ca.pem
```

The certificates in the file take the place of the system's roots for these connections, and they aren't added to them. The name in `api_endpoint` still has to be one that the node's certificate carries. We read the file again for each new connection to Proxmox, so a replaced CA counts at once.

The path has to exist on each host that runs `ocfp` for the bloc, which usually means the bastion as well as the machine that we bootstrap from. ocfp doesn't copy the file. A path that isn't absolute, a file that is missing, empty, or unreadable, a file without a certificate, and a file that holds a private key are all refused with the reason. ocfp never goes on without the file instead.

The key covers the connections that ocfp makes from the bloc config:

- the reads and changes of VMs, disks, and networks during a bootstrap and for the bloc's commands
- the serial console that ocfp uses to make a template
- the `ocfp pve` commands, the power jobs, and the foundation check
- the check of the cluster that a teardown makes
- the lookup of a stemcell pool in `ocfp vault populate`

It doesn't cover these:

- the director's CPI, which checks the certificate against the roots of the director's own VM
- the pool lookups of the environment renders and the check for leftovers after a teardown, which go by the CPI's record or the rendered environment
- the `pmx` context on the bastion, which goes by the CPI's record as well

So `ocfp vault populate` doesn't turn on the CPI's own verifying for a bloc that has `api_ca_file`. It writes `verify_ssl` as false to the CPI's record, unless the record already says true, and then it keeps true. Either way it prints a line that says what the CPI does. The environment renders take their value from that record, so the two always agree.

## Global PVE credential defaults

When you manage several PVE blocs that share the same API token, repeating the credentials in every bloc is error-prone and hard to rotate. The top-level `pve:` section in `~/.config/ocfp/config.yml` lets you set shared credentials once; each bloc inherits them automatically.

### How it works

The config file supports a `pve:` key at the top level, alongside `blocs:`. Any credential field set there becomes the default for every PVE bloc in the file. A bloc can override any individual field — the merge is field-by-field, not all-or-nothing.

```yaml
pve:
  auth_token:   "root@pam!ocfp-shared-token"
  token_secret: "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"

blocs:
  prod:
    provider: pve
    api_endpoint: https://pve.prod.example.internal:8006
    # auth_token and token_secret inherited from global pve: section

  staging:
    provider: pve
    api_endpoint: https://pve.staging.example.internal:8006
    auth_token:   "root@pam!staging-token"   # overrides global auth_token
    token_secret: "yyyyyyyy-yyyy-yyyy-yyyy-yyyyyyyyyyyy"  # overrides global token_secret
```

In this example, `prod` inherits both credential fields from the global section. `staging` supplies its own values for both fields, so the global values are not used for that bloc.

### Precedence rule

If a bloc sets any of `auth_token`, `token_secret`, `username`, or `password`, that field's value wins for that bloc. Otherwise the value falls back to the global `pve:` section. The merge is field-by-field — a bloc may inherit `username` and `password` while overriding `auth_token` and `token_secret`.

### Credential field reference

| Field | YAML key | Purpose | Security note |
|-------|----------|---------|---------------|
| Token ID | `auth_token` | PVE API token in the form `user@realm!token-name` | Do not include the `=<uuid>` part here |
| Token secret | `token_secret` | The UUID secret printed once when the token was created | Treat as a password; never commit to version control |
| Username | `username` | PVE username (alternative to token auth) | Use only when API tokens are unavailable |
| Password | `password` | PVE password for the above username | Token auth is strongly preferred |

Only these four fields are supported in the global `pve:` section. Non-credential fields (`api_endpoint`, `verify_ssl`, `api_ca_file`, `iso_storage`, `nodes`) are always bloc-specific; they cannot be set globally.

### Backward compatibility

Configs without a top-level `pve:` section behave exactly as before — no changes to existing bloc configs are required.

> **Do not commit real credentials.** The global `pve:` section is subject to the same rule as bloc-level credentials: use redacted placeholders in shared config files and inject live values via Vault, environment variables, or local-only files outside version control.

## Run bootstrap

Dry-run first:

```bash
cd ~/w/fivetwenty/studios/ocfp/src/clis/ocfp
./build/ocfp-darwin-arm64 \
  --config ~/.config/ocfp/config.pve.yml \
  --bloc EXAMPLE-pve-bloc \
  bootstrap --bastion --dry-run --output yaml
```

A successful dry-run prints a plan with the keypair name (`<bloc>-keypair`) and the bastion VM name (`<bloc>-bastion`). No API calls are made.

Then run for real:

```bash
./build/ocfp-darwin-arm64 \
  --config ~/.config/ocfp/config.pve.yml \
  --bloc EXAMPLE-pve-bloc \
  bootstrap --bastion -y --trace
```

What it does:

1. Generates an ed25519 keypair under `~/.local/share/ocfp/<bloc>/ssh/id_ed25519`.
2. Creates the PVE firewall security group `<bloc>-bastion` with rules sourced from `allowed_ingress_ips`.
3. Clones `bastion.image` to a new VM `<bloc>-bastion`, applies cloud-init (hostname, SSH keys, network), starts it.
4. Stores VM ID, IP, and state under `~/.local/state/ocfp/<bloc>/state.yml`.

When our state has no record of the bastion, bootstrap first looks for it on every node of the cluster. If a node is offline or doesn't answer and the bastion isn't on the others, bootstrap names that node and stops before it makes a VM, because a second bastion would take the name and the address of the first. We run it again when every node is online.

The bastion's data disk gets the same care. When our state has no record of one, bootstrap reads the config of the VM and every storage that can hold a disk, on every node. If it finds a disk that can be the bastion's data disk, it names the disk and stops, and it doesn't take the disk by itself, because Proxmox doesn't say which bloc a disk belongs to. To keep that disk, we record its ID in the state file under the key that the message names, with the two properties that it gives. To have a new one made, we first move that disk to another VM. Bootstrap also stops, and makes no disk, when a node is offline or a storage doesn't answer. Nobody can list a storage that is disabled in Proxmox, so bootstrap only warns about one.

Bootstrap looks for the artifacts VM in the same way before it makes one, and it stops when a node can't be read. It also stops when it finds the VM and our state has no record of it, because that record holds the access keys and the certificate details that the VM was made with. To keep the VM, we put back a state file that has the record and run bootstrap again. Otherwise an administrator checks whose VM it is and what its disks hold, because a VM with that name may not be ours, and bootstrap changes neither the VM nor its disks. A missing record of the artifacts VM's data disk stops bootstrap in the same way as one of the bastion's.

## After bootstrap

Provision tools on the bastion via SSH (Genesis, BOSH, CF, Vault, Safe, etc.):

```bash
./build/ocfp-darwin-arm64 \
  --config ~/.config/ocfp/config.pve.yml \
  --bloc EXAMPLE-pve-bloc \
  init bastion
```

`init bastion` is idempotent — it writes a `~/.ocfp/provisioned` marker on the bastion and re-runs complete in under a second.

## Guest options on the bastion and artifacts VMs

Both VMs are created with three Proxmox options that differ from the defaults a clone inherits.

`Use tablet for pointer` is set to `No`. The emulated USB tablet exists so a graphical console can do absolute pointing, and neither of these guests is ever driven that way, so all it earns the host is a wakeup for every pointer event.

`Protection` is set to `Yes`. Proxmox then refuses to destroy the guest, and it refuses to remove a disk from it. That is the guard against a mistaken click in the web UI taking away a bastion that holds an operator's deployment trees, or an artifacts VM that holds the bloc's blobstore. Adding a disk is not affected, so the data disk still attaches after the guest is created.

`Start at boot` is set to `Yes`, which is the `onboot` flag. Both VMs start when the Proxmox node boots, so a host restart brings the bastion and the artifacts blobstore back without anyone starting them by hand. Bootstrap sets it on existing blocs the next time it runs, and the change is a config write that does not restart either VM. Worker VMs created by `ocfp scale` do not get it, and neither do templates.

ocfp clears the flag itself wherever a removal is the point. `ocfp teardown` drops it before destroying a guest and before moving a kept data disk off one, and a recycle drops it before destroying the machine it replaced. Teardown never deletes a data disk marked to be kept. When it can't take such a disk off its guest, it leaves the guest and the disk in place and says why. Before `ocfp bootstrap` makes a bastion or an artifacts VM, it checks that the data disk recorded for it is there and on a node the VM can use, and it stops when that isn't so. An operator who runs one of those has already answered the question the flag exists to ask.

All three options are converged on every bootstrap run, so a bloc built before they existed picks them up on the next `ocfp bootstrap`. The bastion gets them from the `Ensure Bastion Guest Options` step, and the artifacts VM gets them on the skip path that an already-deployed artifacts VM takes. Neither needs a rebuild, and blocs on the other providers are untouched, because these options are Proxmox's own.

## Data disks that a teardown keeps

Proxmox destroys every disk that a VM's configuration names, and it can't detach a disk from the VM that owns it. So before `ocfp teardown` destroys a bastion or an artifacts VM that has a kept disk, it moves the disk to another VM, the disk holder, and destroys the VM after that.

The holder is named `ocfpkeep-<bloc>` and tagged `ocfp-disk-holder` and `ocfp-keeps--<bloc>`. It has no OS disk and no network, it never starts, and it is protected. It sits on the node of the VM whose disk it takes, so a bloc whose VMs are on two nodes has a holder on each. No teardown of any bloc deletes it, and `ocfp pve guests` shows it as a holder that takes no power, move, or backup action. The teardown names the disks, their IDs, and the command that deletes them for good. Only a person runs that command.

The bloc's state file records which VM holds each disk, and under what volume ID. The next `ocfp bootstrap` of the bloc takes a disk back only from the holder that the record names, once the holder's name, both tags, the volume ID, and the disk's serial all match. A teardown that stopped after the move and before it saved the new ID leaves the old one in the record, and bootstrap then takes the disk only when the old volume is gone. A node that is offline or can't be read stops a bootstrap that has no data disk to show, because a kept disk could be there. When the record names a holder and no holder that proves to be the bloc's has the disk, bootstrap stops before it makes or attaches anything. A new bloc with the same name as somebody else's holder stops in the same way until it has another name. It makes the new VM on the holder's node, moves the disk back before the VM first starts, and deletes the holder once it has no disk left.

Two organizations can each have a bloc of the same name on one cluster, so a name and tags don't prove whose a holder is. Teardown leaves a holder that the bloc's record doesn't name as it is, makes its own, and says that the other one is there. Bootstrap takes nothing from such a holder, and stops before it makes a VM or a disk unless the disk that the record names is found. The message names the holder, its node, its disks, and the state key to fill in when the disk is this bloc's. There is no flag to skip it.

A teardown keeps the state file and the records of the kept disks. If the file is lost, the next bootstrap stops at the holder, and we put the record back by hand.

Teardown and bootstrap both stop, and change nothing about the disk, when a recorded holder can't be proved to be it by both tags and its name, when one node has two recorded holders, or when two disks carry the same serial. Teardown also keeps a VM whose kept disk carries neither of ocfp's serials, because nothing could find that disk again.

## Testing the artifacts blobstore

`ocfp bastion init` installs:

- the `ocfp` CLI at `/usr/local/bin/ocfp` from the GitHub release matching the operator's version (or a local build when `OCFP_CLI_SOURCE=local`);
- AWS CLI v2 at `/usr/local/bin/aws` (official zip installer); and
- the `blobstores` helper at `~/bin/blobstores` from `scripts/blobstores` in this repo.

The artifacts VM listens on the bloc SDN (e.g. `10.64.64.11:9000`) and the bastion is the closest host with route to it.

For the full TLS trust contract (modes, CA/leaf rotation, and how each consumer resolves trust), see [`artifacts-tls.md`](artifacts-tls.md).

### Quick check (recommended)

From the bastion:

```bash
blobstores validate --bloc ocfp-lab-wayne
```

Expected: reachability OK, `s3 ls` succeeds, each of six buckets prints `head + upload + download + delete`, ending with `all blobstore checks passed`. Exit 0 on success, 2 on any failure, 3 on missing prerequisites.

Subcommands: `validate` (default), `endpoint`, `creds`, `buckets`, `help`. Pass `--bloc <name>` or export `OCFP_BLOC`. TLS is verified by default (see [TLS trust contract](artifacts-tls.md) for the full CA resolution order); pass `--ca-bundle <path>` to override, or `--insecure` as a last resort when no CA is resolvable. `tls.mode: self-signed` blocs have no shared CA to resolve at all, so `validate` fails closed against them unless `--insecure` is passed — see [Upgrading existing blocs](artifacts-tls.md#upgrading-existing-blocs-self-signed-now-fails-closed-in-scriptsblobstores).

### Manual recipes

### 1. Export credentials

Credentials are persisted to Vault when the artifacts VM is created. From the bastion:

```bash
BLOC=ocfp-lab-wayne
EP=https://10.64.64.11:9000   # use http://… if tls.mode is disabled

export AWS_ACCESS_KEY_ID=$(safe get secret/config/$BLOC/mgmt/bosh/blobstores/bosh/creds:access_key)
export AWS_SECRET_ACCESS_KEY=$(safe get secret/config/$BLOC/mgmt/bosh/blobstores/bosh/creds:secret_key)
export AWS_DEFAULT_REGION=us-east-1
```

Alternatively the same values are in the local state file:

```bash
jq -r '.resources["artifacts.'"$BLOC"'-artifacts"] |
       "AK=\(.access_key)\nSK=\(.secret_key)"' \
  ~/.local/state/ocfp/state/$BLOC.json
```

### 2. Reachability and TLS

```bash
# Service answering?
curl -sS -o /dev/null -w "%{http_code}\n" --cacert /usr/local/share/ca-certificates/ocfp-$BLOC-internal-ca.crt $EP/   # 403 or 200 = up

# Inspect cert (bloc CA + SANs)
openssl s_client -connect 10.64.64.11:9000 \
  -servername $BLOC-artifacts </dev/null 2>/dev/null \
  | openssl x509 -noout -subject -issuer -dates -ext subjectAltName
```

For `tls.mode: internal-ca` the cert is signed by the bloc CA in Vault. `ocfp bastion init` already installs it into the bastion's system trust store (`/usr/local/share/ca-certificates/ocfp-$BLOC-internal-ca.crt`, folded into `/etc/ssl/certs/ca-certificates.crt`), so AWS CLI v2 needs it named explicitly via `AWS_CA_BUNDLE` (AWS CLI v2 ships its own bundle and ignores the OS trust store):

```bash
export AWS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt
aws --endpoint-url $EP s3 ls
```

To fetch the CA on a host that hasn't run `bastion init`, use `ocfp artifacts ca` rather than reading Vault directly:

```bash
ocfp artifacts ca --bloc $BLOC --out /tmp/$BLOC-ca.pem
AWS_CA_BUNDLE=/tmp/$BLOC-ca.pem aws --endpoint-url $EP s3 ls
```

Leaf SANs cover `<bloc>-artifacts`, the SDN IP, and the loopback addresses `127.0.0.1`/`::1` (so verification also passes for tools running on the artifacts VM itself); external hostnames will still mismatch.

### 3. List buckets

```bash
export AWS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt
aws --endpoint-url $EP s3 ls
```

Expect six buckets named `<bloc>-mgmt-bosh`, `<bloc>-ocf-bosh`, `<bloc>-ocf-cf-droplets`, `<bloc>-ocf-cf-packages`, `<bloc>-ocf-cf-buildpacks`, and `<bloc>-ocf-cf-resource-pool`.

### 4. Round-trip a probe object

```bash
echo "ping $(date -u +%FT%TZ)" > /tmp/probe.txt
aws --endpoint-url $EP s3 cp /tmp/probe.txt s3://$BLOC-mgmt-bosh/probe.txt
aws --endpoint-url $EP s3 ls   s3://$BLOC-mgmt-bosh/
aws --endpoint-url $EP s3 cp   s3://$BLOC-mgmt-bosh/probe.txt - && echo OK
aws --endpoint-url $EP s3 rm   s3://$BLOC-mgmt-bosh/probe.txt
```

### 5. Sweep every bucket

```bash
for b in mgmt-bosh ocf-bosh ocf-cf-droplets ocf-cf-packages ocf-cf-buildpacks ocf-cf-resource-pool; do
  bucket=$BLOC-$b
  if aws --endpoint-url $EP s3api head-bucket --bucket $bucket 2>/dev/null; then
    echo "OK   $bucket"
  else
    echo "FAIL $bucket"
  fi
done
```

If a host has no CA installed and you need to bypass verification as a last resort, add `--no-verify-ssl` to any `aws` command above — see [TLS trust contract: troubleshooting](artifacts-tls.md#troubleshooting) before reaching for it.

### 6. CLI-side checks

```bash
ocfp artifacts status --bloc $BLOC --json
ocfp artifacts lookup --bloc $BLOC --json
```

Both run from anywhere with a configured `~/.config/ocfp/config.pve.yml`; `lookup` reports the endpoint and credentials, `status` adds the VM power state.

## PVE-specific limitations

The `pve` provider intentionally does not implement these resource types (PVE has no native equivalent):

| Feature | Status |
|---------|--------|
| Public / floating IPs | Not supported — bastion is reachable only on its bridge network. |
| Routers | Not supported — use PVE host routing or upstream gateway. |
| Load balancers | Not supported — deploy HAProxy or similar externally. |

Do **not** pass `--public-ips` or `--routers` to `ocfp bootstrap` against a PVE bloc.

## Troubleshooting

| Symptom | Cause | Fix |
|---------|-------|-----|
| `failed to create provider pve: pve: host URL is required` | `api_endpoint` missing or generic-map field aliases not wired. | Confirm `api_endpoint` is set; ensure ocfp is built from a tree where `internal/cpi/pve/register.go` reads `base_url`/`region`/`auth_token` aliases. |
| `pve: API token or username/password required` | Auth fields didn't propagate from bloc to provider. | Confirm `auth_token` AND `token_secret` are both set (or `username` + `password`). Verify `internal/commands/bootstrap.go::addPVEProviderConfig` adds them to the provider config map. |
| TLS verification errors with `verify_ssl: false` set | Using `pve-apiclient-go v3.1.0` — iota bug leaves `InsecureSkipVerify=false`. | Switch the import path to the renamed module and pin it: rewrite `pve-apiclient-go/v3` imports to `proxmox-apiclient-go/v3`, then `go get github.com/fivetwenty-io/proxmox-apiclient-go/v3@v3.11.0`. A `go get` alone leaves the old imports (and the bug) in place. |
| TLS verification errors with verification intentionally enabled | PVE cert is self-signed or hostname in `api_endpoint` doesn't match cert SAN. | Name the CA that signed the cert in `api_ca_file`, replace the PVE cert with one whose SAN matches `api_endpoint`, or set `verify_ssl: false`. |
| `authentication failed: ... 401 Unauthorized` | `auth_token` and `token_secret` not split correctly — both halves passed as one string. | `auth_token` is the token ID (`user@realm!name`); `token_secret` is the UUID **only**. The `=` separator is constructed by the client. |
| `failed to resolve image ID for <name>` | Template VM doesn't exist or isn't marked as a template, AND the name is not in the auto-provision catalog. | Either rename the bloc's `bastion.image` to a catalog entry (e.g. `ubuntu-noble-template`), or create the template manually per §3 fallback. |
| `pve: template ... auto-provision failed` | Auto-provision dispatched but the download/create/template flow errored. | Read the PVE task log linked in the error; common causes: `iso_storage` doesn't advertise `iso` content, `default_storage` pool full, network egress blocked from PVE node to `cloud-images.ubuntu.com`. |
| `failed to list security groups` / firewall errors | PVE datacenter firewall disabled. | Datacenter → Firewall → Options → Firewall: Yes. |
| Bastion VM created but unreachable | Bridge has no upstream route, or `allowed_ingress_ips` omits the operator IP. | Verify bridge connectivity from the PVE host; add the operator's egress IP to `allowed_ingress_ips`. |

## Reference layout

```
~/w/fivetwenty/studios/ocfp/
├── docs/pve.md                                      # this document
└── src/clis/ocfp/
    ├── cmd/ocfp/main.go
    ├── internal/
    │   ├── commands/bootstrap.go                    # bootstrap CLI command
    │   ├── cpi/pve/                                 # PVE provider
    │   │   ├── client.go
    │   │   ├── compute.go                           # CreateInstance, template clone
    │   │   ├── network.go                           # bridge + SDN
    │   │   ├── register.go                          # NewProvider, field aliases
    │   │   └── storage.go
    │   └── bastion/providers/pve.go                 # bastion init logic
    └── go.mod                                       # github.com/fivetwenty-io/proxmox-apiclient-go/v3 v3.9.2

~/w/proxmox/
├── bosh-proxmox-cpi-release/                        # reference BOSH CPI implementation
│   ├── manifests/vars.yml                           # canonical PVE test settings
│   └── src/pve_cpi/                                 # uses proxmox-apiclient-go v3.9.2
└── proxmox-apiclient-go/                            # upstream Go client (v3.9.2 + HEAD)
```

## See also

- [Proxmox networking modes](src/clis/ocfp/docs/networking/providers/pve.md) — bridge vs SDN, security groups
- [Bastion initialization](src/clis/ocfp/docs/init/bastion.md) — what `init bastion` installs
- [`bosh-proxmox-cpi-release`](../proxmox/bosh-proxmox-cpi-release/) — working reference Go CPI for Proxmox
