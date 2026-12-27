# Bastion Initialization

This document describes the `ocfp init bastion` command, which provisions a bastion host with all necessary tools and configurations for Cloud Foundry operations.

## Overview

The `init bastion` command automates the complete setup of a bastion host by:
- Installing system packages and dependencies
- Setting up CloudFoundry tools (BOSH, CF CLI, Vault, etc.)
- Installing Genesis deployment tools
- Configuring provider-specific CLIs (AWS, STACKIT, Azure, GCP, etc.)
- Installing CF plugins for enhanced functionality
- Setting up the OCFP directory structure and configuration

## Command Usage

```bash
ocfp --bloc <bloc-name> init bastion [flags]
```

### Flags

| Flag | What it does |
|------|--------------|
| `--dry-run` | Logs what each phase would do and changes nothing. A dry run never connects to the bastion. Of the SSH connectivity check that a real run makes before it starts, it makes only the parts that read our own files, and it logs that it didn't check the connection or the host key. The steps that every init runs first, such as the SSH agent forwarding and the `authorized_keys` sync, log what they would do instead of reading or writing anything there. |
| `--force` | Skips the confirmation prompt and reinstalls the ocfp CLI even when the bastion already has the wanted version. A full init run from a workstation still skips a bastion that has the provisioned marker. |
| `--yes`, `-y` | Answers yes to the confirmation prompt and changes nothing else, so unlike `--force` it never reinstalls the ocfp CLI. Without a terminal on stdin, such as in a script or over a non-interactive ssh session, init can't ask, so it stops with an error that names this flag unless `--yes` or `--force` is set. |
| `--resume` | Skips the phases that an earlier run finished. |
| `--parallel` | Runs independent phases in parallel. |
| `--verbose` | Logs in more detail. |
| `--reboot` | Reboots the bastion after a full init succeeds. |
| `--skip-checks` | Skips the prerequisite checks. |
| `--secrets-backend` | Chooses `openbao`, the default, or `vault` for the genesis secrets deployment. |
| `--genesis`, `--ocfp`, `--config`, `--vault-boot-unit`, `--worker` | Each one runs a single narrow mode, as the next section describes. |

### Narrow modes

Each narrow flag runs one piece of init instead of the full phase list, and init refuses more than one of them at a time. A narrow mode runs before init looks for the provisioned marker, so it works on a bastion that init has already provisioned. It does the same work whether we run it from a workstation or on the bastion itself, with one exception for `--config`. The narrow modes ignore `--reboot` and `--resume`. With `--dry-run`, each narrow mode logs what it would install or copy and sends nothing to the bastion, and when we run it on the bastion itself, it runs nothing there either.

- `--genesis`

  Installs or updates Genesis and writes its configuration file.

- `--ocfp`

  Installs or updates the ocfp CLI at `/usr/local/bin/ocfp`, exactly as the `ocfp_cli_setup` phase does, and any failure to install it fails the run. With `--force` it reinstalls the CLI even when the bastion already has the wanted version.

- `--config`

  Copies the workstation's ocfp configuration files to the bastion. On the bastion itself there is no workstation config to copy, so the command fails with a message that says so, and we run it from the workstation instead. The copy replaces the bastion's file, including any change that the `bloc-config.set` jobs made there, so we first copy the bastion's file back to the workstation. See [Reading and editing a bloc's definition](../commands/bloc-config.md).

- `--vault-boot-unit`

  Runs only the `vault_boot_unit` phase, which installs and enables the systemd unit that brings the inception vault back after a reboot. It's the mode for a bastion that init provisioned before the unit existed, and it doesn't start or restart the vault. With `--dry-run` it logs the unit it would install and changes nothing, and `--force` only skips the confirmation prompt, because the install is the same on every run. When the bloc's inception vault was retired, it installs nothing and logs why. A dry run doesn't connect to the bastion, so it can't tell whether the vault was retired.

- `--worker`

  Runs only the `worker_service` phase, which sets up the bloc worker's enrollment (see [The bloc worker](#the-bloc-worker)). It's the mode for a bastion that init provisioned before it had an enrollment address, and it leaves the provisioned marker alone. It makes the same checks as the phase. The full phase list leaves the enrollment service stopped when no address is set, but this mode is asked for by name, so it refuses instead and says where the address comes from. With `--dry-run` it finds and checks the address, logs what it would do, and sends nothing to the bastion.

### Where the modes apply

The five mode flags belong to the bastion component. `ocfp init all`, `aws`, `pve`, `pg`, `cf`, and `bosh` refuse them before they load the config or ask anything, and the error names `ocfp init bastion --<mode>` as the command to run instead.

`ocfp bastion init` runs the same code and takes four of the five mode flags, `--genesis`, `--ocfp`, `--vault-boot-unit`, and `--worker`, with the same rule that only one may be set. It does not take `--config` as a mode, because `--config <path>` on every `ocfp bastion` action is the global flag that names the configuration file, and it works there as it always has. The config-only mode is on `ocfp init bastion --config`. It differs from `ocfp init bastion` in several ways. It never asks for confirmation, so `--force` has no prompt to skip and keeps its one meaning there, which is to reinstall the ocfp CLI. It does not run the prerequisite connectivity check. It does read `dry_run: true` under `init:` in our config file, as `ocfp init bastion` does, so a config that asks for dry runs gets one from either command, and an explicit `--dry-run=false` wins over it. It also reads the top-level `dry-run` key in our config file, as it always has, but that key can only ask for a dry run. Setting it to `false` doesn't turn off the dry run that `init.dry_run` asks for. It has no `--parallel`, `--resume`, `--verbose`, `--reboot`, or `--skip-checks`, so those always stay off. `ocfp bastion provision` and `ocfp bastion recycle` refuse the mode flags.

## Installation Phases

The bastion initialization proceeds through these phases:

1. **prerequisite_check**: Verify system requirements and connectivity
2. **system_setup**: Configure hostname, timezone, and system settings
3. **directories**: Create OCFP directory structure
4. **config_files**: Generate configuration files
5. **ocfp_directories**: Set up OCFP-specific directories
6. **configuration_files**: Deploy environment configurations
7. **repositories**: Add and configure package repositories
8. **packages**: Install system packages via APT
9. **binary_tools**: Install Genesis and CloudFoundry binary tools
10. **snap_packages**: Install tools via Snap (go, kubectl, helm)
11. **cpan_modules**: Install Perl modules for OCFP integration
12. **cf_plugins**: Install CloudFoundry CLI plugins
13. **advanced_tools**: Install additional development tools
14. **environment**: Configure shell and system environment
15. **worker_service**: Set up the bloc worker's enrollment, and leave its service stopped when no enrollment address is set (see [The bloc worker](#the-bloc-worker))
16. **verification**: Verify all installations

## Installed Components

### Core System Packages
- **Build Tools**: gcc, make, build-essential, libtool
- **Version Control**: git, tig
- **Text Processing**: gawk, sed, grep, ripgrep, ack-grep
- **Network Tools**: curl, wget, rsync, s3cmd
- **Compression**: tar, gzip, unzip
- **Development**: python3, python3-pip, perl, cpanminus, ruby
- **Editors**: vim, vim-common

### CloudFoundry Tools
- **BOSH CLI** (v7+): Infrastructure orchestration
- **CF CLI** (v8): CloudFoundry command-line interface
- **CredHub CLI** (v2.9+): Credential management
- **UAA CLI**: User Account and Authentication
- **Genesis**: Deployment kit manager
- **Safe**: Vault CLI wrapper
- **graft**: YAML templating tool, installed as `spruce` (a spruce-compatible
  drop-in) from the `fivetwenty-io/tap` Homebrew tap
- **spruce-orig**: upstream Spruce, kept alongside graft under its own name
- **Vault**: Secret management

### CloudFoundry Plugins
- **targets**: Switch between multiple CF targets
- **top**: Monitor CF applications and resource usage
- **logs**: Enhanced log streaming and filtering
- **app-autoscaler-plugin**: Manage application auto-scaling policies

### Provider-Specific Tools
- **STACKIT CLI**: STACKIT cloud provider management
- **AWS CLI v2**: Amazon Web Services management
- **Azure CLI**: Microsoft Azure management
- **GCP SDK**: Google Cloud Platform management
- **OpenStack CLI**: OpenStack cloud management
- **pmx**: Proxmox CLI (VE / PBS / PDM), installed on PVE bastions from the
  `fivetwenty-io/tap` Homebrew tap

### Development Tools
- **Node.js** (via NVM): JavaScript runtime
- **Bun**: A fast JavaScript runtime and toolkit that init installs into `~/.bun/bin`. Init skips the install when `~/.bun/bin/bun` already runs, even though that directory is not on the provisioning shell's `PATH`.
- **Neovim**: Modern text editor
- **Snap Tools**: go, kubectl, helm
- **yq**: YAML processor
- **fly**: Concourse CI/CD

## Recent Fixes and Updates

### Idempotency and Performance Optimizations (2025-10-22)
**Fixed**: Time reporting accuracy and added intelligent idempotency checks

The bastion initialization now includes three major improvements:

1. **Accurate Time Reporting**
   - Fixed critical bug where start time was never set, causing wildly incorrect duration reporting
   - Duration now accurately reflects actual provisioning time
   - Progress ETA calculations are now correct

2. **Fast Re-initialization**
   - Added early exit check via `~/.ocfp/provisioned` completion marker
   - Re-running `init bastion` on already-provisioned system now completes in <1 second
   - Previous behavior: Re-run took 5-12+ minutes even with idempotency checks
   - New behavior: Immediate exit with confirmation message

3. **Optimized Script Execution**
   - Provisioning script checks for completion marker before running any checks
   - Eliminates overhead of checking already-installed packages/tools
   - Each provisioning step remains idempotent for partial re-runs

**Behavior Changes**:
- First run: Normal provisioning (5-12 minutes depending on system)
- Subsequent runs: Instant exit (~0.5 seconds)
- Partial re-provisioning: Remove `~/.ocfp/provisioned` marker to force re-run

**Example Output** (Already Provisioned):
```bash
$ ocfp --bloc 520-aws-wayne init bastion
✓ Bastion already fully provisioned - skipping initialization
  Provisioned at: 2025-10-22 14:32:15
```

**Force Re-provisioning**:
```bash
# Remove completion marker on remote bastion
ssh bastion-host 'rm ~/.ocfp/provisioned'

# Re-run initialization
ocfp --bloc 520-aws-wayne init bastion
```

### CredHub CLI Download (v2.9.50+)
**Fixed**: Repository migration and URL format change

The CredHub CLI repository moved from `cloudfoundry-incubator` to `cloudfoundry` organization, and the binary naming convention changed to include architecture.

- **Old URL**: `https://github.com/cloudfoundry-incubator/credhub-cli/releases/download/${VERSION}/credhub-linux-${VERSION}.tgz`
- **New URL**: `https://github.com/cloudfoundry/credhub-cli/releases/download/${VERSION}/credhub-linux-amd64-${VERSION}.tgz`

This fix resolves the `curl: (22) The requested URL returned error: 404` error during the repositories phase.

### App-Autoscaler Plugin (v4.1.2+)
**Added**: CF plugin for application auto-scaling

The app-autoscaler-plugin is now automatically installed from the CF-Community repository, enabling:
- Dynamic application scaling based on custom metrics
- Schedule-based scaling policies
- Resource threshold-based scaling
- Integration with CF Application Runtime

Installation method:
```bash
cf install-plugin -r CF-Community app-autoscaler-plugin
```

The CF-Community repository (`https://plugins.cloudfoundry.org`) is automatically added during initialization if not already present.

## Configuration

### Bloc Configuration

Customize bastion provisioning in your bloc configuration file (e.g., `~/.config/ocfp/520-aws-wayne.yml`):

```yaml
bastion:
  # Genesis configuration
  genesis:
    enabled: true
    repo: "git@github.com:RubidiumStudios/genesis"   # default
    branch: "v3.2.x-dev"                               # default

  # Git configuration
  git:
    user:
      name: "Your Name"
      email: "your.email@example.com"

  # Tool overrides
  tools:
    enable: []   # Enable additional tools
    disable: []  # Disable specific tools

  # Binary tool overrides
  toolOverrides:
    vault:
      version: "1.20.4"  # Pin specific version
    bosh:
      version: "7.5.2"

  # CF Plugin configuration
  cfPlugins:
    enable: ["app-autoscaler-plugin"]
    disable: []  # Disable specific plugins

  # CF Plugin overrides
  cfPluginOverrides:
    app-autoscaler-plugin:
      force: true        # Force reinstall
      version: "4.1.2"   # Pin specific version
    targets:
      githubRepo: "cloudfoundry-community/cf-targets-plugin"
      version: "latest"
```

### Git identity (`bastion.git.user`)

Genesis needs a git identity before `repo-init` will create a deployment repository, so we should set both `bastion.git.user.name` and `bastion.git.user.email` in the bloc config. When either key is missing, `ocfp init bastion` warns on the client and on the bastion, and it hands `repo-init` a placeholder identity derived from the bloc name (for example `ocfp bastion (ocfp-cf1-lab)` with the address `ocfp-bastion@ocfp-cf1-lab.invalid`) for that step alone. The placeholder never reaches the bastion's global git config, so any real commit we make from the bastion still needs these two keys set, or a manual `git config --global user.name` and `user.email`.

```yaml
bastion:
  git:
    user:
      name: "Your Name"
      email: "your.email@example.com"
```

### GitHub over port 443 (`bastion.githubSshPort`)

Some site firewalls inspect outbound port 22, so the TCP connect to github.com succeeds but the SSH banner never arrives, and every `git@github.com` clone on the bastion hangs or fails. Set `githubSshPort: 443` (or `github_ssh_port: 443`) and the bastion's `~/.ssh/config` sends github.com traffic to `ssh.github.com` on port 443 with matching `[ssh.github.com]:443` entries in `known_hosts`, while the default of 22 keeps the direct connection. Only 22 and 443 are accepted, and any other value fails config validation.

```yaml
bastion:
  githubSshPort: 443
```

### Bastion SSH Keys (`bastion.keys`)

Inject SSH public keys into the bastion's `~/.ssh/authorized_keys` during `ocfp init bastion`. This allows additional users to SSH directly into the bastion host.

```yaml
bastion:
  keys:
    alice: "ssh-ed25519 AAAA... alice@example.com"
    bob: "github/bob-github-username"
    carol: "gitlab/carol-gitlab-username"
```

Each entry maps a label (used as a comment in `authorized_keys`) to a key spec.

Key spec formats:

- **Direct public key** — one OpenSSH public key on a single line, of any type OpenSSH reads, including `ssh-ed25519`, `ssh-rsa`, `ecdsa-sha2-*`, and the security-key types `sk-ssh-ed25519@openssh.com` and `sk-ecdsa-sha2-nistp256@openssh.com`. The key body must decode as a real key, and the line may not carry options such as `from=` or `command=`. DSA keys and certificates are refused

- **`github/<username>`** — fetches all public keys from `https://github.com/<username>.keys`

- **`gitlab/<username>`** — fetches all public keys from `https://gitlab.com/<username>.keys`

- **`github.com/<username>`** and **`gitlab.com/<username>`** — the same lookups written as hosts, with an optional `https://` in front and an optional `.keys` at the end, so a pasted `https://github.com/<username>.keys` works as it reads

The short `github/` and `gitlab/` forms take the username exactly as written, so `gitlab/alice.keys` names the account `alice.keys`, not `alice`. In every form, a username containing `/`, `..`, `?`, `#`, `%`, or whitespace is refused, so an entry can never fetch from a path other than that user's keys.

An entry that matches none of these, such as a bare username with no `github/` or `gitlab/` in front, prints a warning naming the bloc and the entry each time the config loads, so commands that only read the bloc keep working. `ocfp init bastion` treats the same entry as an error and stops before anything touches the bastion, so a bastion never comes up with a teammate's key quietly missing. A bare username is never guessed to be a GitHub or GitLab account. The warning and the error repeat only the first line of the value, cut short, so a private key pasted there by mistake is not printed.

Keys already present in `authorized_keys` are skipped (deduplicated). A lookup that fails, such as a username GitHub does not know, logs a warning and the run continues with the other entries.

A dry run reads every entry in the same way, so an entry that a real run would refuse fails the dry run too. It then logs how many direct keys it would make sure are present and which GitHub and GitLab accounts it would fetch keys for, and it doesn't fetch any keys or contact the bastion.

### Jumpbox Users

The bloc config does not set the users of the jumpbox. The management services job sets them when it deploys the jumpbox. When we deploy the jumpbox without that job, we list its users under `params.users` in the jumpbox env file, or add them with the jumpbox kit's `users add` addon, which writes them to `ops/users.yml`. The deploy loads that file only when the env file sets `params.users_file: ops/users.yml`. We use one or the other, because a deploy ignores the file whenever the env file sets `params.users`, even to an empty list.

The `jumpbox.users` field and the older top-level `users` field are no longer used. A bloc config that still sets either one loads, and `ocfp` prints a warning that names the field. Users that an earlier version stored in Vault at `secret/config/<bloc>/mgmt/jumpbox/users` are left there, and nothing reads them.

### Environment Variables

Provider-specific environment variables are automatically configured:

**AWS**:
```bash
AWS_ACCESS_KEY_ID=<from-config>
AWS_SECRET_ACCESS_KEY=<from-config>
AWS_DEFAULT_REGION=<from-config>
```

**STACKIT**:
```bash
STACKIT_PROJECT_ID=<from-config>
STACKIT_ORG_ID=<from-config>
STACKIT_REGION=<from-config>
```

**Azure**:
```bash
AZURE_SUBSCRIPTION_ID=<from-config>
AZURE_TENANT_ID=<from-config>
AZURE_CLIENT_ID=<from-config>
AZURE_CLIENT_SECRET=<from-config>
```

### Shell PATH

Every shell on the bastion puts `~/bin` first, then Homebrew's `/home/linuxbrew/.linuxbrew/bin` and `/home/linuxbrew/.linuxbrew/sbin`, and then the rest of `PATH` in the order it already had. Each directory appears only once, and empty entries are dropped. `~/bin` is added only when the directory exists, and the Homebrew directories are added only when Homebrew is installed. If nothing is left after that, as with a `PATH` made only of colons, the shell gets `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`.

The `shell_environment` phase keeps this order by writing a block between the lines `# >>> ocfp PATH order (managed by ocfp) >>>` and `# <<< ocfp PATH order (managed by ocfp) <<<`. The block goes at the end of `~/.bashrc`, which the phase creates when it is missing, and at the end of `~/.profile`, `~/.bash_profile`, and `~/.bash_login` when each of those files exists. The phase runs on every init, so when an installer appends its own `PATH` line, the next init moves the block back to the end and removes any other copy of it from the file. A file that already ends with the current block is not rewritten. Any other file is replaced in one step. The phase stages the new content in a copy of the file in the same directory, so the copy keeps the file's mode, owner, and group, and then renames the copy over the file. An interrupted init therefore leaves either the old file or the new one, never a partly written file. When the rc file is a symlink, the phase updates the file it points to and leaves the link in place.

The phase checks each file's markers before it writes anything. If a file has a begin marker without a matching end marker, or an end marker without a begin marker, the phase warns and leaves that file alone, because it could otherwise cut off whatever follows the marker. For `~/.bashrc` that also means the one-time OCFP configuration is not added until the markers are fixed.

Two inits on the same account take turns through a lock on `~/.ocfp/rc-path.lock`. If the lock is still busy after 30 seconds, the phase warns and leaves the rc files for the next init rather than failing.

Installers such as bun and nvm append to the rc files without taking that lock. To keep their lines, the phase keeps an exact copy of each file as it read it, and just before the rename it compares that copy with the live file. If the file changed in between, the phase reads it again and rebuilds the new content, up to three times. If the file is still changing after the third try, the phase warns and leaves it alone for the next init.

An existing bastion converges to the new order on the next `ocfp init bastion`, including the `/etc/environment` and `/etc/profile.d/ocfp.sh` changes. Before `init bastion` looks for the provisioned marker, it runs the shell environment script and the system environment script once each, in the same way for a bastion that is already provisioned and for a new one. A failure there only logs a warning. A dry run changes nothing.

`/etc/profile.d/ocfp.sh` applies the same ordering right after it loads Homebrew's environment, so a login shell has the right order before it reads the user's own files.

A command run over a non-interactive SSH session reads none of those files, because Ubuntu's `~/.bashrc` returns early when the shell is not interactive. For those sessions the `system_environment` phase also rewrites the `PATH` line in `/etc/environment` so that the two Homebrew directories come first, followed by the existing entries without duplicates. It does this only when Homebrew is installed. `/etc/environment` cannot refer to `$HOME`, so `~/bin` is not part of that line.

The phase rewrites every `PATH` line it recognizes and keeps each line's indentation, its `export` prefix, and its quoting. It recognizes a line made of optional indentation, an optional `export `, and then `PATH=` followed by a value that is either unquoted with no spaces, quotes, or `#`, or wrapped whole in one kind of quote that does not appear inside it. If any line sets `PATH` some other way, for example with a trailing `#` comment, unbalanced quotes, or a backslash, or a `PATH` line holds no directories, the phase leaves `/etc/environment` exactly as it was and warns with the line number and the reason. Only a file with no `PATH` line at all gets a new one, built from Ubuntu's default `PATH`.

## Directory Structure

After initialization, the bastion will have this structure:

```
$HOME/
├── .ocfp/
│   ├── config/              # OCFP configuration files
│   ├── logs/
│   │   └── provision/       # Initialization logs
│   └── provisioned          # Completion marker
├── ocfp/
│   ├── cli/                 # OCFP CLI binaries
│   ├── genesis/             # Genesis source checkout (built into /usr/local/bin/genesis)
│   ├── kits/                # Kit checkouts, one directory per kit (bosh, cf, ...)
│   └── deployments/         # Genesis deployment repos, one directory per kit
├── deployments/             # Deployment manifests
├── bin/                     # User binaries
└── .ssh/                    # SSH keys and config
```

### Genesis Source Build

Genesis is built from the checkout at `~/ocfp/genesis`. On every run the CLI points that checkout's `origin` at the configured repository, fetches the configured branch, and resets the local branch onto the remote tip, so changing `genesis.repo` or `genesis.branch` and re-running `ocfp init bastion` takes effect on an existing bastion. The build itself runs only when the commit embedded in the installed binary, as printed by `genesis --version`, differs from the checkout's HEAD or the binary was packed from a dirty tree. An unchanged bastion skips the build.

### Genesis Deployment Repositories

The deployment root at `~/ocfp/deployments` holds one directory per kit, so `bosh/`, `cf/`, `openbao/`, `concourse/`, and the rest each hold the env files for every environment of the bloc. The mgmt and ocf environments of a bloc both live in `bosh/`, for example, as `ocfp-<bloc>-mgmt.yml` and `ocfp-<bloc>-ocf.yml`.

Before any repository is initialized, the `ocfp-configure` phase clones the kit for every dev-mode deployment into `~/ocfp/kits/<kit>` and links `~/ocfp/deployments/<kit>/dev` to it. The clones come from the public genesis-community repositories over HTTPS, so the bastion needs no GitHub key for this step, and they run whether or not `deployments.url` is set. A kit checkout that is already there is fast-forwarded instead when it's clean and on the branch that init would clone. That's `kit_branch` when the deployment entry sets one, and otherwise it's the upstream's default branch. Init leaves a checkout on any other branch, or one with local changes, exactly as it is and logs a warning. So changing `kit_branch` doesn't move an existing checkout, and we either switch it ourselves or move it aside so that init clones it again. A kit tree that was copied in by hand, with no `.git` inside it, is also left as it is. Two optional keys on a deployment entry in the bloc config steer the clone: `kit_repo` replaces the repository URL, and `kit_branch` names the branch to check out, as in this example:

```yaml
deployments:
  concourse:
    kit_branch: github-oauth-teams
  jumpbox:
    kit_repo: https://github.com/example/jumpbox-genesis-kit.git
    kit_branch: wireguard
```

Init treats the `dev` link the same way. When nothing is at `~/ocfp/deployments/<kit>/dev` yet, init creates it as a link to the kit checkout. When a link there already points somewhere else, init leaves it alone and logs a warning, and it does the same when `dev` is a real directory. When `deployments.url` is set, init clones the deployments repository into `~/ocfp/deployments` only when that directory is empty, and it fast-forwards a checkout that's already there. A directory that holds files but has no `.git` is left as it is with a warning, so we move it aside ourselves when we want init to clone the repository there.

During the same phase the CLI runs `genesis repo-init` once for each dev-mode deployment directory that does not yet have a `.genesis/config`. Genesis only accepts a bare repository name and creates the repo under the current directory, and its `--force` flag deletes an existing target, so the CLI stages each repo in a private temporary directory with `genesis repo-init -l ~/ocfp/kits/<kit> --skip-vault --no-commit <kit>` and moves only the resulting `.genesis` into `~/ocfp/deployments/<kit>/`. Env files, `ops/` directories, and an existing `dev` symlink in that directory are left alone. A `dev` symlink to the kit is created only when none exists.

A clone that fails is tried three times, with a pause of 5 and then 15 seconds. When a kit still can't be cloned, init goes on to set up the others, and the phase then fails with the name of every missing kit. Check that the bastion can reach the kit's repository and that `kit_repo` and `kit_branch` are right, then run `ocfp init bastion` again, which clones what is missing.

A deployment whose kit has not been staged under `~/ocfp/kits/<kit>` is skipped with a notice, and a directory that already has `.genesis/config` is skipped. If `genesis repo-init` itself fails, for example because a prerequisite tool is missing, the phase fails rather than continuing with no repo. Release-mode deployments arrive with their `.genesis` from the deployments repository and are not initialized here.

Init then makes a git repository of each deployment directory that holds a `.genesis` and is not in a repository yet, because the environment file editor can save a file only in one. The first commit takes the `.gitignore` and the env and ops files, which are the `.yml` files at the top of the directory and in its `ops/`. No other file is added, and no remote is set. The commit is made under `bastion.git.user`, or under a placeholder when the bloc config names no git user, and init writes no global git config for it. A directory that is already a repository, or that sits inside one, such as a deployments root that was cloned from `deployments.url`, is left exactly as it is. When the bastion has no `ocfp` that can check the files for secrets, init makes no repository, says so, and names what to run first.

The `.gitignore` keeps out `.genesis/`, the `dev` link, and the usual names of files that hold secrets, such as `creds.yml`, private keys, and create-env state. When the directory already has a `.gitignore`, init adds its lines at the end. An env or ops file that holds a literal secret isn't committed. Init names the deployment, and its debug log names the file. The editor shows that file as untracked and won't save it until we move the secret to vault and commit the file ourselves.

Every `ocfp init bastion` that we run from a workstation checks this before it looks for the provisioned marker, so running it again repairs a bastion that an older ocfp built. The check needs an ocfp on the bastion that can read env files. When the one there is too old, init says so and makes no repository.

The bastion runs the bloc's inception vault on raft storage, and ocfp refuses to start it with a safe older than v1.27.0, the first release whose `safe target` and `safe local` offer `--keep-current`. When the bastion installs its tools, it installs the latest safe release if no safe is at `/usr/local/bin/safe` or if the one there reports a release older than v1.27.0, and it keeps one that is current enough, so running the provisioning again downloads nothing. It keeps a safe whose version it cannot read, such as a development build, and warns, and it also warns when the latest release is still older than v1.27.0. [The Inception Vault](../inception-vault.md) covers the vault's ports, files, and recovery, and how ocfp judges a development or pre-release build of safe.

A script on the bastion that succeeds leaves its warnings only in the debug log, so init prints the ones that need us itself, once each, and says what to do next. They cover a kit, a `dev` link, or the deployments repository that stayed as it was, a deployment whose secrets provider wasn't set, an env file that wasn't committed, a skipped or unchecked vault populate, a placeholder git identity, a safe that is too old, a tool or cf plugin that couldn't be installed, and a disk that is nearly full. A full init skips the phases once the bastion is provisioned, so most of these name the command to run on the bastion rather than another init.

The `genesis-secrets-providers` phase then wires each repository to a vault. While the bloc is still being bootstrapped, safe on the bastion has the bloc's inception target, named after the bloc with an `-inception` suffix, and the phase runs `genesis secrets-provider <alias>` in each deployment directory with that alias, so Genesis writes the `secrets_provider` block in `.genesis/config` itself. If Genesis refuses, the phase merges the same block into the file with graft, using the port the bastion resolves for the inception vault. When that fails too, init names the deployment and goes on with the others. Once the bloc vault has its own safe target, named after the bloc with a `-mgmt` suffix, the phase takes a block that names the inception vault out instead, so that deployment follows the system safe target. A block that names the bloc's own `-mgmt` target stays as it is, because `ocfp vault migrate` put it there. When a repository's block names any other safe target or none at all, or when its `.genesis/config` can't be read, the phase names that repository and fails before it changes any of them. If safe has no current target at that point, the phase selects the bloc vault's target. It also selects it when the current target is exactly the bloc's own inception target, which older releases of ocfp always made current and which stops holding the bloc's secrets once the bloc vault is up. It never switches or clears any other target the operator chose, a sibling bloc's inception target included, it selects nothing while the bloc vault has no target, and when it can't tell whether a target is current it leaves things as they are. The phase goes by which of the bloc's targets exist and never by safe's current target, because the current target belongs to the operator and anyone can move it, and ocfp registers its own targets without selecting them. A sibling bloc's inception target never counts, since the phase matches the bloc's own target name exactly. When no bloc is named, the phase still uses the current target when its name contains `inception`. Both `safe target` and `safe targets` print on stderr, so the phase reads both streams. Before any of this runs, the embedded genesis in each repository is refreshed with `genesis embed`.

### Inception vault after a reboot

The `vault_inception` phase runs `ocfp vault inception` on the bastion, which registers the bloc's `<bloc>-inception` safe target without selecting it. A freshly provisioned bastion has no current safe target, so once the command succeeds, the phase selects `<bloc>-inception` when safe has no current target at all. That way bare `safe` commands and the smoke scripts reach the bloc's vault through bootstrap. When a target is already current, the phase leaves it as it is. It also selects nothing when safe cannot say what is current, and it warns when the bloc's target is missing. Later, the `genesis-secrets-providers` phase moves the current target from `<bloc>-inception` to `<bloc>-mgmt` once the bloc vault is up.

The `vault_boot_unit` phase runs right before `vault_inception` and installs the systemd unit that brings the bloc's inception vault back after the bastion reboots. It first checks that `/usr/local/bin/ocfp` has `ocfp vault start`, and it fails the init when it does not. It then writes the template to `/etc/systemd/system/ocfp-vault@.service` and the bloc's drop-in to `/etc/systemd/system/ocfp-vault@<bloc>.service.d/operator.conf`, checks both with `systemd-analyze verify` when that command is installed, reloads systemd, and enables the bloc's instance, `ocfp-vault@<bloc>.service`. It does not start the instance, because `vault_inception` is what starts the vault during init. The phase uses passwordless sudo, as the other system phases do, and it fails the init when the unit cannot be installed or enabled. A dry run logs what it would install and changes nothing.

The unit is a system unit that runs as the user that bastion init connects as. The template names no user, and the bloc's drop-in names that user and its home, so each bloc on a bastion can run as its own operator. It waits for `ocfp-dataset.service`, which mounts the operator's home from the data disk on a PVE bastion, and for the network. At boot it runs `ocfp vault start --bloc <bloc>` once, and only when the bloc's `unseal.keys` exists. That command reopens the existing vault with its saved keys or refuses, and it never archives a vault or starts a new one. `ocfp vault teardown` disables the unit after it has archived the vault, and it leaves the drop-in in place.

Both phases are skipped when the bloc's inception vault was retired, which init learns from a record on the bastion. [Stopping and teardown](../inception-vault.md#stopping-and-teardown) says where the record is and what init does when it can't read it.

A bastion that init provisioned before this phase existed doesn't have the unit, and a full init run from a workstation skips that bastion because of its provisioned marker. We install the unit there with `ocfp init bastion --vault-boot-unit`, either from the workstation or on the bastion itself, and it runs this phase and nothing else.

We check the unit with `systemctl status ocfp-vault@<bloc>.service`, and we read the last boot's run with `journalctl -b -u ocfp-vault@<bloc>.service`. [The Inception Vault](../inception-vault.md) describes what `ocfp vault start` does in each case, the unit's settings, and each error the command can return.

### pmx Context (PVE only)

On a PVE bloc, the `pmx_context` phase runs right after `vault_populate`, while the inception vault is still reachable, and builds the bastion's `pmx` context from the PVE CPI credentials that phase just wrote to `secret/config/<bloc>/mgmt/cpi/pve`. Before this phase, an operator had to build that context by hand with `safe get` and a long `pmx ctx add` command; the phase now does it for them on every init, so a fresh bastion (or a re-run with `--force`) always has a working, authenticated `pmx` context named `<bloc>-cpi` and selected as the active one. It reads those credentials through the bloc's own safe target, named with `-T`, which is the `<bloc>-mgmt` target once the bloc vault has one and the `<bloc>-inception` target until then, so it never depends on which target is current. When the bloc has neither target, the phase fails and says so. The `vault_populate` check and the health check name the bloc's target the same way. The phase is a no-op, logged rather than failed, on every provider other than PVE.

The script reads `host`, `node`, `token_id`, and `token_secret` from the CPI record with `safe get`, using the same vault path builder that wrote the record, so the bloc name and environment segment are never hand-spelled in either place. It fails the phase with a clear error naming the missing key if any of those four are absent, since `vault_populate` must have run first. It also reads `port` and `verify_ssl` the same way, falling back to `8006` and to the bloc config's `verify_ssl` value (or `false`) when an older vault record predates those keys. `token_id`, which vault stores in the form `user@realm!tokenname`, is split on `!` with `cut` into the `--username` and `--token-id` values `pmx ctx add` expects, exactly as an operator's manual recipe would.

`token_secret` reaches `pmx ctx add --secret` straight from a `safe get` command substitution and is never assigned to a named variable, so it cannot end up in a log line or a debug trace; the bastion scripts never run under `set -x` for the same reason. The `pmx ctx add` call always carries `--force` and `--select`, so a re-run replaces the context instead of failing with "already exists," and `--insecure` is added only when the resolved `verify_ssl` is not `true`. Once the context is written, the phase checks that `pmx`'s config file, `~/.config/pmx/config.yml` by default, is mode `0600`, and tightens it if it is not, since that file holds every context's token secret in plaintext. It finishes by confirming the new context appears in `pmx ctx list` and that `pmx version --context <bloc>-cpi` authenticates against the live PVE API, failing the phase if either check does not confirm the context works.

### Bastion host keys

Each bastion has SSH host keys of its own, and they are how we know we're talking to that bastion. Our `known_hosts` file trusts them, the `bastion_host_key` phase records the ed25519 key's fingerprint in the bloc's vault, and the bloc worker signs its enrollment request with the same key. On a bastion with a data disk, `ocfp-dataset.service` keeps a copy of the keys in `<mountpoint>/system/ssh`, which is `/data/system/ssh` by default. At every boot it copies them back over `/etc/ssh` before `sshd` starts. That copy is why a recycled or rebuilt bastion comes back with the keys it had.

A PVE bastion template carries no host keys, because every bastion cloned from it would share them. The template seed removes `/etc/ssh/ssh_host_*` before it converts the VM to a template. When a new bastion first boots with a blank data disk, `ocfp-dataset` generates its rsa, ecdsa, and ed25519 keys, comments them `root@ocfp-bastion`, and saves them to the data disk, so the first copy it keeps is this bastion's own. A clone with no data disk gets its keys from cloud-init, which the `99-ocfp-keep-host-keys.cfg` drop-in tells to generate any type that's missing. That drop-in also keeps `ssh_deletekeys` off, because a recycled bastion restores its keys from the data disk before cloud-init runs, and cloud-init must not delete them.

Templates that older ocfp releases built still hold the keys their seed boot generated, and every bastion cloned from one presents the same keys, each commented with the template's hostname, such as `root@ubuntu-resolute-bastion-template`. The `bastion_host_key` phase checks for them before it records anything. It reads every `/etc/ssh/ssh_host_*_key.pub` on the bastion, and when a key's comment names a host ending in `-template`, it generates new rsa, ecdsa, and ed25519 keys. It writes them to the data disk copy first and then to `/etc/ssh`, removes every other `ssh_host_*` file from both places, and restarts `sshd`, which leaves open sessions alone. Because the data disk copy changes first, no later boot can restore the template's keys. The phase then reads the new ed25519 key over the session it already has, and it proves in a separate handshake that the bastion holds that key. Next it puts the key in our `known_hosts` in place of the template's key for the address init dialed, and it records the fingerprint. A bastion whose keys are its own is left alone, so a recycled bastion keeps its keys. If the check or the replacement fails, the phase records nothing and stops init, and the next run tries again.

For a bastion that already exists, running `ocfp bastion init` for its bloc again is all it takes. Other machines and other addresses that trusted the template's key, such as a Tailscale name, will report a changed host key on their next connection, and that's expected, because the key they hold was never this bastion's alone. A template that still carries host keys keeps handing them to new clones until it is rebuilt, though each new bastion has its keys replaced the first time init runs.

## Verification

The initialization process includes comprehensive verification:

### Tool Verification
```bash
# CloudFoundry tools
cf --version
bosh --version
credhub --version
vault --version
safe --version

# graft, the spruce-compatible merge tool, linked as `spruce`
graft --version
spruce --version

# upstream spruce, kept alongside graft
spruce-orig --version

# Genesis
genesis --version

# Provider tools (as applicable)
aws --version
stackit --version
az --version
gcloud --version
pmx --version

# Operator helper scripts (~/bin)
blobstores help
```

### OCFP CLI on the bastion

The `ocfp_cli_setup` phase puts the `ocfp` binary at `/usr/local/bin/ocfp` on the bastion, writes its shell completions from the installed binary, and links it into `~/bin`. By default the bastion downloads the published release from [fivetwenty-io/ocfp-cli](https://github.com/fivetwenty-io/ocfp-cli/releases) that matches the version of `ocfp` you are running, verifies the archive against the release's `SHA256SUMS`, and installs the binary. When the installed `ocfp version` already reports the wanted version the download is skipped, unless you pass `--force`. Only a release build carries a version with a matching asset. A `make build` binary is stamped with `git describe` output such as `v0.1.0-3-gabc1234` or `v0.1.0-dirty`, and the ldflags default is `dev`, so any of those gets the latest release instead. The download runs on the bastion, so it uses the bastion's outbound internet and the same `GITHUB_TOKEN` the other tool installs use.

Three settings control this. The source and the version can each come from the bloc config or from the environment, and the environment wins when both are set. The trust comes only from the bloc config. An unknown source, an unknown trust, or an unsafe version pin is a configuration error and stops the run, even in a full `init bastion`.

```yaml
bastion:
  ocfpCli:            # ocfp_cli also works
    source: release   # release (default) or local
    version: 0.1.0    # optional pin; omit to match the operator's ocfp
    trust: release    # release (default) or test; test needs the local source
```

| Variable | Effect |
|----------|--------|
| `OCFP_CLI_SOURCE` | `release` (default) downloads the GitHub release on the bastion. `local` uploads a binary built on this machine. |
| `OCFP_CLI_VERSION` | Pins the release to install, with or without a leading `v`. `latest` asks for the newest release. |
| `OCFP_BINARY_PATH` | Path to a linux binary to upload. When the file exists it implies `local` unless `OCFP_CLI_SOURCE` says otherwise. A path that does not exist is ignored. |

The local source exists for developing `ocfp` itself. It looks for `OCFP_BINARY_PATH`, then `./build/ocfp-linux-amd64` from `make build-linux`, then the same file next to the running binary, and finally the usual developer checkout under `~/w/fivetwenty/studios/ocfp`. In a full `init bastion` a failed install is logged and the run continues only when the bastion already has an `ocfp` at `/usr/local/bin/ocfp`. When nothing is installed the phase fails, because the later vault and configure steps would otherwise skip silently. With `--ocfp` any install failure is fatal, since installing the binary is the whole job. Both `ocfp init bastion --force` and `ocfp bastion init --force` reinstall even when the wanted version is already present.

Both sources replace the bastion's `ocfp` in the same way. Init writes the new file beside the installed one, under a name that no other run has, and checks it there. The file must match its SHA-256 and run on this bastion, and when the worker's setup asks for it, it must also have `worker enroll` and `worker when-idle`. Init then syncs the file to disk and renames it into place, so anyone who starts `ocfp` in the meantime finds a whole one. When a check fails, init removes the new file and the installed `ocfp` stays exactly as it was. A run that was cut off can leave its file behind as `/usr/local/bin/.ocfp.new.*`, and the next run that replaces `ocfp` removes it once it is an hour old.

The rename waits for the bloc worker. The new `ocfp` takes the lock that every job holds until it ends, through its own `worker when-idle`, or through the installed one's when the new one is an older release that lacks the command. When a job or an upgrade of the worker is running, the installed `ocfp` stays. A full `init bastion` says so, goes on with the `ocfp` that is there, and names `ocfp init bastion --bloc <bloc> --ocfp` as the command to run when the job has ended. The `--ocfp` mode fails with the same words. When neither `ocfp` has `worker when-idle`, init replaces the installed one only if `/data/ocfp-owner` doesn't exist, because no job runs without it. Otherwise the replacement is refused, and the reason says how to choose an `ocfp` that has the command.

Init goes on with the `ocfp` it finds only when that one's signing roots are not known to differ from the bloc's trust. A bloc with `trust: test` needs an `ocfp` that names the test roots, and a release bloc never keeps one that does. The later phases run whichever `ocfp` is installed. A phase that needs a command which that `ocfp` lacks says so, and it either skips the part that needs it or fails.

Vault populate runs with the bastion's `ocfp`, and an older one writes only what it knows. Init compares that version with its own and, when they differ, names both and says what to run. For a bloc that pins a version with `bastion.ocfpCli.version`, it says to change the pin first. When the `ocfp` that ran is a copy in the login's home directory, which init finds before the installed one, it says to move that copy away. When the bastion has no `ocfp` at all, vault populate is skipped, and init says that too.

The `trust` setting says which signing roots the bastion's ocfp trusts. A release build trusts only the shipped roots, and that is the default. A lab that signs its artifacts with the public test root sets `trust: test`, which needs the lab binary that `make build-lab` writes to `build/ocfp-linux-amd64-lab`. The bloc build makes it for us. It looks for an ocfp checkout in the same places the local source searches, and it runs `make build-lab` there when the lab binary is missing or was built from another commit than the checkout's HEAD. When no checkout is found, the run stops and names the target, and an `OCFP_BINARY_PATH` that names an existing file is used as it stands. Before any upload, the bloc build reads the binary's Go build information and refuses one whose signing roots differ from the trust, so a test-root binary never reaches a release bloc's bastion, and a shipped binary never reaches a test bloc's. Trust comes only from the bloc config, never from the environment or from the system that manages the bloc, so nothing outside the operator's own config can change it. Test trust implies the local source, and the run refuses `trust: test` together with `source: release`, because a release only ever trusts the shipped roots.

The bastion's ocfp reports its trust in `ocfp version --output json`, whose `signingRoots` field reads `test` or `shipped`. The local source uploads its checked binary on every run, so it always replaces the bastion's ocfp. The release source skips the download when the bastion's ocfp already reports the wanted version, but only when that ocfp's JSON version output names the shipped roots. Any other answer reinstalls, whether it names the test roots, carries no roots field, or can't be read, so a release bloc whose bastion still runs a lab build of the same version gets the release reinstalled. The worker enrollment reads the bastion's `signingRoots` and the sha256 digest of its ocfp, and it compares them with the ocfp the bloc wants, which for a local source is the checked binary's digest. When either differs, it updates the bastion's ocfp before it changes anything else, and it stops with the reason when the update still leaves a different ocfp.

### The bloc worker

The `worker_service` phase sets up the bloc worker's enrollment on the bastion. It installs the enrollment service, writes the bloc's enrollment address to the bastion, and asks the bloc's managing system to enroll the bastion. A person approves the request in the bloc's workers panel, and the bastion then downloads, verifies, and installs its worker on its own. Nothing on the workstation or the bastion waits for us after the approval.

The enrollment address names the org's managing system and how to reach it. The bloc's Workers tab there shows the command below with the address and the bloc's name filled in, next to a Copy button, and it shows the address by itself under the command. The screen where we register the bloc shows neither.

```bash
OCFP_WORKER_ENROLLMENT='<address>' ocfp init bastion --bloc '<bloc>' --worker
```

The command has `--worker` because a full init skips a bastion that is already provisioned, so it would never get to the enrollment. For a bastion that hasn't been bootstrapped yet, we leave `--worker` off, and the full init then sets up the enrollment along with everything else.

Copying that command is the usual way the address reaches init. When we run init some other way, it looks for the address in this order and uses the first source that settles it.

1. The environment variable `OCFP_WORKER_ENROLLMENT`.

2. The bloc's own config, under `bastion.worker.enrollment`.

3. The CLI's user config at `$XDG_CONFIG_HOME/ocfp/config.yml`, under the same key.

4. This workstation's records. Each time init writes an address to a bastion, it keeps a copy in that bloc's data directory, which it trusts because only it wrote them.

5. The addresses on the bastions of the workstation's other blocs, which init reads over SSH with a 10-second limit for each bastion.

```yaml
bastion:
  worker:
    enrollment: https://console.example.com/#/enroll/...
```

| Variable | Effect |
|----------|--------|
| `OCFP_WORKER_ENROLLMENT` | The enrollment address for the bloc. It overrides `bastion.worker.enrollment`. |

When the records hold exactly one address, init uses it, and the other bastions only check that choice. When the records are empty and the other bastions hold exactly one address, init uses that one, prints its host and the bloc whose bastion held it, and records it. When the sources disagree, or hold more than one address, the workstation serves more than one org. Which org a bloc enrolls in is a decision only a person can make, so init refuses and asks for the setting. An address set in the environment or a config that doesn't decode is an error, and init names the setting it came from.

The address travels to the bastion only as a file over SFTP or SCP, and never in a command line. Init never logs it or prints it, and it prints only the address's host when it names where an address came from.

When no source holds an address, the full phase list still installs the enrollment service and leaves it stopped. It prints one line that says where the command with the address appears. Once the address is in place, `ocfp init bastion --bloc '<bloc>' --worker` starts the service. The `--worker` mode asks for the enrollment by name, so with no address it refuses with the same pointer and changes nothing on the bastion.

The phase works in this order.

1. It probes the bastion with a read-only script for the operator user, the bastion's ed25519 host key, and whether the bastion's ocfp has `worker enroll` and `worker when-idle`. When that ocfp is older, the phase puts the configured ocfp in place first and refuses when it still lacks either command. A bastion with no ed25519 host key at `/etc/ssh/ssh_host_ed25519_key` is refused, because the request is signed with that key.

2. It creates the worker's directory, writes the worker's loopback key and the bastion record, and installs the worker's systemd unit. When any of them changed, it restarts a running worker. The bastion's ocfp does all of this under the lock that every job holds until it ends, so no job starts until the change is done. The paragraphs after this list say what happens when a job is running already.

3. It uploads the address and runs `ocfp worker enroll prepare` as root. Prepare places the bloc's name and the address in `/etc/bloc-worker/`, generates the worker's keys, signs the request with the host key, and starts `bloc-enroll.service`.

4. It waits up to 30 seconds for the service's first answer, and then it prints the bastion's host key fingerprint, the request's confirmation code, the approval link, and where the request stands.

When the worker is running a job, the phase waits up to five seconds for the job to end. After that it leaves the worker, its enrollment, and the bastion's `ocfp` as they were, and the full phase list goes on with the rest of its work. Init says that the bloc worker wasn't updated because it is running a job, and it names `ocfp init bastion --bloc <bloc> --worker` as the command to run when the job has ended. The `--worker` mode has no other work to do, so it fails with the same words. Init gives the same answer while `ocfp worker upgrade` runs, and it names the upgrade in place of the job.

A bastion with no worker yet runs no job, so the phase goes ahead there. When the phase can't read the lock in `/data/ocfp-owner`, a job might be running, so it changes nothing and fails with the reason, as an upgrade does.

The approval link opens the request in the bloc's workers panel. The person who approves it checks that the panel shows the same host key fingerprint and confirmation code that init printed.

Before this phase, the `bastion_host_key` phase records the bastion's host key and then writes the bloc registration file at `$XDG_DATA_HOME/ocfp/<bloc>/registration.json` on the machine where init ran. The file holds the format name `ocfp-bloc-registration-v1`, the bloc's name, its provider, and the bastion's host key fingerprint, and none of them is a secret. Init prints one line that names the file. Choosing that file in the bloc registration form fills in the bloc name, the provider, and the host key, so a bloc registered from it already holds its bastion's key, and approving the worker's request needs no confirmation code. When the file can't be written, init says so and goes on, because the form also takes the fingerprint that this phase prints.

A bloc that was bootstrapped before the file existed has none, and `ocfp bastion registration --bloc <bloc>` writes it without another bootstrap. The command reads the host key fingerprint that the bootstrap recorded in the bloc's vault and keyscans the bastion's ed25519 host key. When the two match, it writes the same file, byte for byte, that this phase writes. It refuses and writes nothing when the vault records no fingerprint, when the bastion can't be reached, or when the bastion presents another key, and a mismatch names both fingerprints so a rebuilt bastion is easy to tell from a wrong address.

The phase leaves these files on the bastion.

- `/etc/bloc-worker/`

  The root-owned enrollment directory. It holds the address, the bloc's name, and the request that prepare signed.

- `bloc-enroll.service` and its path units

  The enrollment service, which runs `ocfp worker enroll run` as the unprivileged user `bloc-enroll`. It keeps the request pending until a person answers it, and after the approval it stages the verified worker binary for a root job to install. Once the worker runs, the job removes the enrollment service.

- `/data/bloc-worker/<bloc>/`

  The worker's directory, owned by the operator with mode 0700. It holds the bastion record and the loopback key, and after the approval it holds the worker's credentials.

- `bloc-worker@.service` and its `operator.conf` drop-in

  The worker's systemd unit, installed in `/etc/systemd/system`. Each bloc runs as the instance `bloc-worker@<bloc>.service`, as the same operator user the inception vault's unit runs as. The unit starts only once the install job has put `/usr/local/bin/bloc-worker` in place.

The loopback key lets the worker reach its own bastion's sshd and nothing else. The phase adds it to the operator's `~/.ssh/authorized_keys` with `from="127.0.0.1,::1"`, so the key is useless from any other address.

On the bastion, `ocfp worker enroll show` prints where the enrollment stands, and it needs no root. When the address changes, `sudo ocfp worker enroll configure '<address>'` writes the new one and starts the service. A rerun of init on a bastion whose worker is installed keeps the worker and its enrollment, brings its unit and files up to date, and says that the enrollment is finished.

A rerun of init keeps the enrollment request that the bastion already has. That is right while the request waits, and it doesn't help once a person rejected the request, or removed the worker before it was installed. To ask again with new keys, we run this on the bastion.

```bash
sudo ocfp worker enroll prepare --start --anew
```

It signs a new request, says which request it drops, stops the enrollment service, puts the new request in place, and starts the service again. It uses the enrollment address that the bastion already holds, and the bastion keeps its host key, so the panel shows the same fingerprint. When the signing fails, the old request stays in use. If somebody approved the old request before we ran the command, its worker never starts, so we also remove that worker in the bloc's workers panel. Nothing runs this command on its own.

The command refuses while the bloc worker is installed. When a person removed an installed worker in the bloc's workers panel, we run `sudo ocfp worker retire` on the bastion, and then the command that the bloc's Workers tab shows.

To upgrade an enrolled worker, we copy the new release's files into one directory on the bastion and run `sudo ocfp worker upgrade --from <dir>` there. The directory holds `bloc-worker-manifest.json`, `bloc-worker-signing-key.json`, and `signing-key-revocation.json`, the `.sig` file beside each of them, and `bloc-worker-linux-<arch>` for the bastion's architecture. The files are signed, so it doesn't matter how they travel. Upgrade verifies them as the install does before it changes anything, and it installs the bytes it verified. The worker keeps its keys, its ID, and its enrollment, so nobody approves the bastion again.

Upgrade refuses while the worker runs a job, and it has no flag to force it, so we run it again once the job has ended. No job starts while it works. It keeps the old binary as `/usr/local/bin/bloc-worker.prev`, puts the new one in place, restarts the worker, and waits up to a minute for the new worker to write `connected.json` in its directory, which it does once its managing system first answers. Then the version floors rise and the old binary goes. When the file doesn't come, upgrade puts the old worker back, starts it, says so, and fails, and the floors stay where they were. A worker built before this feature never writes the file, so an upgrade to one always goes back.

An upgrade that is cut short, by a power cut for example, leaves either the old or the new binary in place whole, and the worker starts from it. Running upgrade again finishes the upgrade or takes it back. Upgrading to the version that is installed already changes nothing.

Upgrade needs a worker that is already enrolled. On a bastion whose worker was never installed, or whose enrollment isn't finished, it refuses and changes nothing, so we enroll the worker there first.

To move a bastion to another managing system, we retire its installed worker with `sudo ocfp worker retire` on the bastion. Retire asks for the bloc's name, and `--yes` skips the question. It refuses while the worker runs a job, and it has no flag to force it, so we run it again once the job has ended. No job starts while it works. When it can't read the lock that a job holds, it refuses too and says why. It stops and disables `bloc-worker@<bloc>.service`, and it moves the worker's directory and the owner record in `/data/ocfp-owner` into a new archive under `/data/bloc-worker-retired/<bloc>-<UTC time>/`, which only root can read. It copies the enrollment address and the install job's status into the archive and removes them, and it removes the worker binary last. The worker's directory comes back with its loopback key, its bastion record, and an empty spool, and the bloc's name stays in `/etc/bloc-worker/bloc`. Retire never deletes the archive, and the version floors stay, so the next worker's version must be at least the retired one's. Afterward, `configure` or `await` starts a new enrollment. Retire talks to no managing system, so we remove the old worker in the old system's workers panel as a separate step. On a bastion with no installed worker, retire says so and changes nothing.

A bloc whose name isn't of the form `ocfp-<name>` can't enroll a worker. The full phase list skips the enrollment for it with a warning, and `--worker` refuses.

A dry run finds and checks the address on our workstation, asks no other bastion, writes no record, and sends nothing to the bastion. It refuses wherever the real run would refuse on our workstation.

A full `init bastion` from a workstation skips a bastion that has the provisioned marker, and `--force` does not change that. To enroll the worker on a bastion that init already provisioned, we run `ocfp init bastion --worker` with the address in place, either from the workstation or on the bastion itself. It runs this phase and nothing else, and it leaves the marker in place.

### Operator helper scripts

The `helper_scripts` phase installs self-contained bash tools from the OCFP
CLI repo's `scripts/` tree into `~/bin` on the bastion. They are pure shell
wrappers around already-installed CLIs (`safe`, `aws`, `curl`) — re-runs of
`init bastion` overwrite them with the operator-host source.

| Script | Purpose |
|--------|---------|
| `blobstores` | Validate the bloc's ocfp-artifacts RustFS endpoint (reachability + bucket round-trip sweep) |

Operator host search order for each helper:

1. `$OCFP_HELPER_SCRIPTS_DIR/<name>`
2. `./scripts/<name>` (when running ocfp from the CLI repo)
3. `<exe-dir>/../scripts/<name>` and `<exe-dir>/scripts/<name>`
4. `~/w/fivetwenty/studios/ocfp/src/clis/ocfp/scripts/<name>`

A missing source is logged and skipped — old operator checkouts still complete `init bastion`.

### Plugin Verification
```bash
# List installed CF plugins
cf plugins

# Verify app-autoscaler plugin
cf autoscaling-apps
cf autoscaling-policy --help
```

### Log File
Detailed logs are saved to:
```
~/.local/state/ocfp/logs/provision/bastion-init-YYYYMMDD-HHMMSS.log
```

## Troubleshooting

### Common Issues

#### 1. Package Repository 404 Errors
**Symptom**: `curl: (22) The requested URL returned error: 404`

**Causes**:
- Repository moved or renamed
- Binary naming convention changed
- Version API endpoint changed

**Resolution**: Check the tool's GitHub releases page and update configuration URLs.

#### 2. debconf Warnings
**Symptom**:
```
debconf: unable to initialize frontend: Dialog
debconf: falling back to frontend: Teletype
```

**Impact**: Harmless warnings that occur during non-interactive package installation over SSH.

**Resolution**: No action required - packages install correctly despite warnings.

#### 3. Snap Package Installation Slow
**Symptom**: Snap package installation takes 30+ seconds per package

**Cause**: Snap daemon initialization and package download

**Resolution**: This is expected behavior - snap packages are larger and require daemon setup.

#### 4. CF Plugin Installation Fails
**Symptom**: init says that it couldn't install a plugin of the cf CLI, and goes on. The debug log can show `Error: Plugin <name> does not exist in repository`.

**Causes**:
- CF-Community repository not added
- Plugin name mismatch
- Network connectivity issues
- GitHub refused or rate-limited the lookup of the plugin's release

**Resolution**:
```bash
# Manually add CF-Community repository
cf add-plugin-repo CF-Community https://plugins.cloudfoundry.org

# List available plugins
cf repo-plugins -r CF-Community

# Install plugin manually
cf install-plugin -r CF-Community app-autoscaler-plugin
```

#### 5. Genesis Tool Download Failures
**Symptom**: Failed to download genesis/safe/spruce-orig tools

**Cause**: GitHub API rate limiting or network issues

**Resolution**: Wait a few minutes and retry initialization with `--force` flag.

### Phase-Specific Debugging

If initialization fails at a specific phase, you can examine the generated provisioning script:

```bash
# View the generated script
cat /tmp/provision-bastion.sh

# Check the phase that failed
grep -A 20 "Phase failed: <phase-name>" ~/.local/state/ocfp/logs/provision/bastion-init-*.log

# Manually execute specific sections
ssh bastion-host 'bash -s' < /tmp/provision-bastion.sh
```

### Re-initialization

To force re-initialization:

```bash
# Remove provisioned marker
rm ~/.ocfp/provisioned

# Run initialization with force flag
ocfp --bloc <bloc-name> init bastion --force
```

## Examples

### Basic Initialization
```bash
# Initialize bastion for AWS bloc
ocfp --bloc 520-aws-wayne init bastion

# Expected output:
# [1/15] Starting phase: prerequisite_check
# ✓ Phase completed: prerequisite_check (2.1s)
# [2/15] Starting phase: system_setup
# ✓ Phase completed: system_setup (12.2s)
# ...
# ✓ Bastion provisioning completed successfully
```

### Dry Run
```bash
# See what would be installed without making changes
ocfp --bloc 520-aws-wayne init bastion --dry-run
```

A full dry run lists the files that init would write, and then each phase it would run. The list starts with the config files in the bastion user's home directory and their modes, and then it covers the system files, which are `/etc/profile.d/ocfp.sh`, the entries init sets in `/etc/environment`, and the APT keys and repository lines. It doesn't read the bastion, so it can't show how a file differs from the copy that's already there. When init only creates a file that's missing, the dry run lists that file as one it creates unless it's already there. A full dry run that we start on the bastion itself lists each phase but prints no list of files. Every dry run, full or narrow, ends with a line that says it finished without changing anything, instead of the line a real run prints when its work is done. A full dry run's closing summary says the same thing. Its status reads `Dry run finished without changing anything`, it counts the phases as previewed rather than completed, and in JSON or YAML output the summary event reports no completed phases and carries `dry_run: true`, `changed: false`, and a `previewed_phases` count. When a full dry run stops at a phase that the real run would fail at, its summary status reads `Dry run failed without changing anything`, and it counts the phases before that one as previewed and the one it stopped at as failed. A dry run with `--resume` skips the phases that the checkpoint marks as done, as the real run does, and its summary counts them as skipped rather than previewed.

A dry run also leaves the resume checkpoints on our workstation as it found them. When a real run has failed partway, we can preview the bloc with `--dry-run` and still pick up from the failed step with `--resume` afterwards.

A dry run still makes the checks that two phases make on our own workstation before they reach the bastion. The `config_files` phase reads our ocfp config and narrows it to the bloc, and the `ocfp_cli_setup` phase settles where the ocfp CLI comes from and looks for a local build when we ask for one. So a dry run stops with the error the real run would give when the config is missing, when it doesn't hold the bloc, or when `OCFP_CLI_SOURCE` names a source that doesn't exist. When the local build is missing, a real run keeps the ocfp already on the bastion and fails when there is none, and a dry run logs that it couldn't look. A dry run never connects, so it doesn't check whether the bastion is already provisioned or whether its host key matches, and it logs each check it skipped. A phase that a resumed run skips is skipped by its dry run too, along with its checks.

Before a real run connects, it finds the bastion's address and SSH key, and a dry run finds them in the same way. It reads the bloc's state, and it asks the provider for the address when neither our config nor the state names it, so it fails where the real run fails to find them. Those lookups only read, though. When the bloc has no state directory, a real run creates one and a dry run doesn't. When the bloc has no key file, a real run writes the key from our config to the bloc's key directory, and a dry run reads the key from the config instead and logs the path it would write it to. Apart from its own log and active-command lock files, a dry run writes nothing on our workstation. The AWS SDK keeps a credential cache of its own, though, and when the address lookup reaches EC2 through an SSO profile, the SDK may refresh the cached token under `~/.aws/sso/cache`.

The other `ocfp init` components have dry runs of their own, which make the same read-only part of the SSH check and refuse wherever their real runs would refuse. [Component Initialization](components.md#dry-run) describes them, along with `ocfp init all --dry-run`.

### Force Re-initialization
```bash
# Completely re-provision bastion
ocfp --bloc 520-aws-wayne init bastion --force
```

### Selective Re-provisioning
For manual selective re-installation, SSH to the bastion and run specific sections:

```bash
# Re-install CF plugins only
ssh bastion-host
cf install-plugin -r CF-Community app-autoscaler-plugin -f

# Update a specific tool
curl -fsSL "https://github.com/cloudfoundry/credhub-cli/releases/download/2.9.50/credhub-linux-amd64-2.9.50.tgz" -o /tmp/credhub.tgz
tar -xzf /tmp/credhub.tgz -C /tmp
sudo install /tmp/credhub /usr/local/bin/credhub
credhub --version
```

## Performance Considerations

### Initial Provisioning Times
Typical initialization times for **first-time provisioning**:
- **Small systems** (2 vCPU, 4GB RAM): 8-12 minutes
- **Medium systems** (4 vCPU, 8GB RAM): 5-8 minutes
- **Large systems** (8+ vCPU, 16GB+ RAM): 3-5 minutes

### Re-initialization Performance (NEW)
**Already provisioned systems**: < 1 second

The initialization now includes intelligent completion detection:
- Checks for `~/.ocfp/provisioned` marker before any provisioning steps
- Exits immediately if bastion is already fully provisioned
- Eliminates overhead from checking already-installed packages

### Phase Duration Breakdown
Phases with longest duration (first-time provisioning only):
1. **packages**: APT package installation (2-4 minutes)
2. **snap_packages**: Snap daemon and package installation (1-3 minutes)
3. **advanced_tools**: Binary tool downloads and compilation (1-2 minutes)
4. **cf_plugins**: CF plugin installation (30-90 seconds)

**Note**: Re-running init on already-provisioned systems bypasses all phases and completes instantly.

## Security Considerations

### Credential Management
- Never commit credentials to configuration files
- Use environment variables or secure vaults for sensitive data
- Rotate credentials regularly

### SSH Keys
- The initialization process respects existing SSH keys
- New SSH keys are generated only if none exist
- Private keys are set to mode 0600 automatically

### Package Verification
- All binary tools are downloaded from official GitHub releases
- Package signatures are verified where available
- APT repositories use GPG key verification

### Network Security
- Tools are downloaded over HTTPS
- APT repositories use signed packages
- CF-Community plugin repository uses HTTPS

## Integration with OCFP Workflows

### Post-Initialization Steps

After bastion initialization, typical next steps:

1. **Initialize Vault**:
```bash
ocfp vault init
```

2. **Bootstrap Infrastructure**:
```bash
ocfp bootstrap
```

3. **Configure Genesis Deployments**:
```bash
cd ~/deployments/vault
genesis init -k vault
```

4. **Verify CF Connectivity**:
```bash
cf login -a https://api.system.example.com
cf apps
```

5. **Test App-Autoscaler Plugin**:
```bash
cf autoscaling-apps
cf autoscaling-policy my-app
```

### Continuous Maintenance

Keep bastion tools updated:

```bash
# Update APT packages
sudo apt update && sudo apt upgrade -y

# Update CF CLI
sudo apt install --only-upgrade cf8-cli

# Update CF plugins
cf install-plugin -r CF-Community app-autoscaler-plugin -f

# Update Genesis tools
genesis update
```

## See Also

- [Component Initialization](components.md) for `ocfp init aws`, `gcp`, `pve`, `pg`, `bosh`, `cf`, and `all`
- [Bastion Tailscale](bastion-tailscale.md) for joining the bastion to a tailnet at first boot (PVE and other no-public-IP providers)
- [Security Groups](../networking/security-groups.md) for the 7 default security groups created during bootstrap
- [Networking Overview](../networking/README.md) for the full networking bootstrap flow
- [CF App-Autoscaler Documentation](https://github.com/cloudfoundry/app-autoscaler-cli-plugin)
- [Genesis Documentation](https://genesisproject.io)
- [BOSH CLI Documentation](https://bosh.io/docs/cli-v2/)
- [CloudFoundry CLI Documentation](https://docs.cloudfoundry.org/cf-cli/)
- [CredHub Documentation](https://docs.cloudfoundry.org/credhub/)
