package provision

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/deployments"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// OCFPManager handles OCFP-specific provisioning tasks.
type OCFPManager struct {
	config   *config.Config
	provider string
	log      logger.Logger
	modes    *deployments.Resolver
}

// NewOCFPManager creates a new OCFP manager.
func NewOCFPManager(provider string, cfg *config.Config, modes *deployments.Resolver) *OCFPManager {
	if modes == nil {
		modes = deployments.NewResolver(cfg)
	}

	return &OCFPManager{
		config:   cfg,
		provider: provider,
		log:      logger.Get(),
		modes:    modes,
	}
}

// GenerateVaultInceptionScript generates script for vault inception setup.
func (om *OCFPManager) GenerateVaultInceptionScript(_ctx context.Context) string {
	lines := make([]string, 0, 16) //nolint:mnd // rough capacity for script header + locator + execution
	lines = append(lines, "# Vault inception setup")
	lines = append(lines, "")

	// Use OCFP CLI locator to find the installed binary
	lines = append(lines, om.generateOCFPCLILocator()...)
	lines = append(lines, om.generateVaultInceptionExecution()...)

	return strings.Join(lines, "\n")
}

// GenerateOCFPConfigureScript generates the script that sets up the genesis
// deployment repositories on the bastion: kit checkouts, their dev symlinks,
// and `genesis repo-init` for each dev-mode deployment directory.
//
//nolint:funlen // Script generation requires many statements
func (om *OCFPManager) GenerateOCFPConfigureScript(_ctx context.Context) string {
	resolver := om.resolver()
	defaults := defaultDeploymentNamesFor(om.config.SecretsBackendName())
	names := om.mergeDeploymentNames(defaults, resolver.Configured())
	devDeployments, releaseDeployments := om.partitionDeployments(names)

	kitRepos := make(map[string]string, len(devDeployments))
	kitBranches := make(map[string]string, len(devDeployments))

	for _, name := range devDeployments {
		kitRepos[name] = resolver.KitRepo(name)
		kitBranches[name] = resolver.KitBranch(name)
	}

	lines := make([]string, 0, scriptBufferOCFPBase)
	lines = append(lines, "# OCFP deployments setup")
	lines = append(lines, "")

	lines = append(lines, om.generateOCFPCLILocator()...)

	lines = append(lines, fmt.Sprintf("GLOBAL_DEPLOYMENTS_URL=%q", resolver.GlobalURL()))
	lines = append(lines, `DEPLOYMENTS_ROOT="${HOME}/ocfp/deployments"`)
	lines = append(lines, `KITS_ROOT="${HOME}/ocfp/kits"`)
	lines = append(lines, "DEV_DEPLOYMENTS="+formatShellArray(devDeployments))
	lines = append(lines, "RELEASE_DEPLOYMENTS="+formatShellArray(releaseDeployments))
	lines = append(lines, "")

	lines = append(lines, "log_info 'Preparing OCFP deployments'")
	lines = append(lines, `mkdir -p "${DEPLOYMENTS_ROOT}"`)
	lines = append(lines, `mkdir -p "${KITS_ROOT}"`)
	lines = append(lines, "")

	lines = append(lines, generateDeploymentsRepoBlock()...)
	lines = append(lines, "")

	lines = append(lines, generateReleaseDeploymentsCheck()...)
	lines = append(lines, "")

	lines = append(lines, "# Ensure dev-mode deployment directories exist")
	lines = append(lines, `for deployment in "${DEV_DEPLOYMENTS[@]}"; do`)
	lines = append(lines, `    DEPLOY_PATH="${DEPLOYMENTS_ROOT}/${deployment}"`)
	lines = append(lines, `    if [ ! -d "$DEPLOY_PATH" ]; then`)
	lines = append(lines, `        log_info "Creating dev deployment directory: ${deployment}"`)
	lines = append(lines, `        mkdir -p "$DEPLOY_PATH"`)
	lines = append(lines, "    fi")
	lines = append(lines, "done")
	lines = append(lines, "")

	lines = append(lines, generateKitCheckoutBlock(kitRepos, kitBranches)...)
	lines = append(lines, "")

	lines = append(lines, om.generateGenesisRepoInitScript()...)
	lines = append(lines, om.generateDeploymentReposBlock()...)
	lines = append(lines, generateMissingKitsBlock()...)

	return strings.Join(lines, "\n")
}

// generateReleaseDeploymentsCheck looks for the directory of each release-mode
// deployment, which arrives with the deployments repository.
func generateReleaseDeploymentsCheck() []string {
	return []string{
		"# Verify release-mode deployments are present",
		`for deployment in "${RELEASE_DEPLOYMENTS[@]}"; do`,
		`    DEPLOY_PATH="${DEPLOYMENTS_ROOT}/${deployment}"`,
		`    if [ -d "$DEPLOY_PATH" ]; then`,
		`        log_success "Release deployment available: ${deployment}"`,
		"    else",
		`        log_warning "Release deployment directory missing: ${deployment}"`,
		"        " + tellOperator("The ${deployment} deployment is in release mode, but it has no directory on the bastion. "+
			"Make sure that the deployments repository has one, and then update that repository's checkout on the bastion."),
		"    fi",
		"done",
	}
}

// generateDeploymentsRepoBlock clones or updates the deployments repository
// at DEPLOYMENTS_ROOT when GLOBAL_DEPLOYMENTS_URL is set. A checkout is
// fast-forwarded and an empty directory is cloned into. A directory that
// holds files but no .git is an operator's work, so it is left as it is with
// a warning; init used to delete it and clone over it. No message prints the
// URL, because it can carry a token.
func generateDeploymentsRepoBlock() []string {
	return []string{
		`if [ -n "$GLOBAL_DEPLOYMENTS_URL" ]; then`,
		`    if [ -d "${DEPLOYMENTS_ROOT}/.git" ]; then`,
		`        log_info 'Updating deployments repository'`,
		`        if git -C "${DEPLOYMENTS_ROOT}" fetch --all --prune && git -C "${DEPLOYMENTS_ROOT}" pull --ff-only; then`,
		`            log_success 'Deployments repository updated'`,
		"        else",
		`            log_warning 'Failed to update deployments repository - please verify connectivity and credentials'`,
		"            " + tellOperator("Init couldn't update the deployments repository on the bastion, so its checkout stays as it was. "+
			"Check that the bastion can reach the repository and that no commit or change in the checkout is in the way, and then run 'git pull --ff-only' in it."),
		"        fi",
		`    elif [ -n "$(ls -A "${DEPLOYMENTS_ROOT}" 2>/dev/null)" ]; then`,
		`        log_warning "${DEPLOYMENTS_ROOT} holds files but is not a git checkout, so init leaves it as it is and does not clone the deployments repository into it"`,
		"        " + tellOperator("The deployments directory on the bastion holds files but isn't a git checkout, so init didn't clone the deployments repository into it. "+
			"To use that repository, move the files aside, clone it there, and put back what you want to keep."),
		"    else",
		`        log_info 'Cloning deployments repository'`,
		`        if git clone "$GLOBAL_DEPLOYMENTS_URL" "${DEPLOYMENTS_ROOT}"; then`,
		`            log_success 'Deployments repository cloned'`,
		"        else",
		`            log_error 'Failed to clone deployments repository'`,
		"            " + tellOperator("Init couldn't clone the deployments repository to the bastion. "+
			"Check that the bastion can reach the repository and is allowed to read it, and then clone it there."),
		"        fi",
		"    fi",
		"fi",
	}
}

// generateKitCheckoutBlock clones or refreshes the kit checkout for every
// dev-mode deployment and links the deployment's dev directory to it.
//
// Init clones what is missing and fast-forwards a clean checkout that is on
// the branch it would clone, which is the configured kit_branch or, without
// one, the upstream's default branch. A checkout on another branch or with
// local changes is the operator's, and so is a dev link that points
// elsewhere or a dev that is a real directory: each is left as it is with a
// warning. Init used to switch such a checkout back to its branch, pull into
// it, and repoint dev with ln -sfn.
//
// A clone that fails is tried again, after a pause. A kit that still can't be
// cloned is noted for generateMissingKitsBlock, which fails the phase once the
// other kits are done.
//
//nolint:funlen // Script generation requires many statements
func generateKitCheckoutBlock(kitRepos, kitBranches map[string]string) []string {
	return []string{
		"# Clone or refresh the kit checkout for every dev-mode deployment.",
		"# The kits come from genesis-community over HTTPS, so this runs whether or",
		"# not a deployments repository is configured. A kit tree that was rsynced",
		"# in by hand (no .git), a checkout on another branch or with local changes,",
		"# and a dev that does not link to the checkout are all left as they are.",
		"declare -A KIT_REPOS=" + formatShellAssoc(kitRepos),
		"declare -A KIT_BRANCHES=" + formatShellAssoc(kitBranches),
		"KITS_MISSING=()",
		`for deployment in "${DEV_DEPLOYMENTS[@]}"; do`,
		`    KIT_REPO="${KIT_REPOS[$deployment]}"`,
		`    KIT_BRANCH="${KIT_BRANCHES[$deployment]:-}"`,
		`    KIT_DIR="${KITS_ROOT}/${deployment}"`,
		`    if [ -d "${KIT_DIR}/.git" ]; then`,
		`        KIT_WANT="$KIT_BRANCH"`,
		`        if [ -z "$KIT_WANT" ]; then`,
		`            KIT_WANT="$(git -C "${KIT_DIR}" symbolic-ref --quiet --short refs/remotes/origin/HEAD 2>/dev/null || true)"`,
		`            KIT_WANT="${KIT_WANT#origin/}"`,
		"        fi",
		`        KIT_HEAD="$(git -C "${KIT_DIR}" symbolic-ref --quiet --short HEAD 2>/dev/null || true)"`,
		`        if [ -z "$KIT_WANT" ]; then`,
		`            log_warning "${deployment} kit at ${KIT_DIR} has no configured branch and its upstream names no default, so init leaves it as it is"`,
		"            " + kitStaysNotice("the bloc sets no branch for it and its checkout names no default one. "+
			"Set the kit's kit_branch in the bloc's config, and update the checkout yourself."),
		`        elif [ "$KIT_HEAD" != "$KIT_WANT" ]; then`,
		`            log_warning "${deployment} kit at ${KIT_DIR} is on ${KIT_HEAD:-a detached HEAD} rather than ${KIT_WANT}, so init leaves it as it is"`,
		"            " + kitStaysNotice("its checkout is on another branch than the one the bloc asks for. "+
			"If that isn't on purpose, switch the checkout to that branch and run 'git pull --ff-only' in it."),
		`        elif [ -n "$(git -C "${KIT_DIR}" status --porcelain 2>/dev/null || true)" ]; then`,
		`            log_warning "${deployment} kit at ${KIT_DIR} has local changes, so init leaves it as it is"`,
		"            " + kitStaysNotice("its checkout has local changes. If you don't need them, remove them and run 'git pull --ff-only' in it."),
		`        elif git -C "${KIT_DIR}" pull --ff-only --quiet; then`,
		`            log_success "${deployment} kit updated ($(git -C "${KIT_DIR}" rev-parse --short HEAD))"`,
		"        else",
		`            log_warning "Failed to fast-forward ${deployment} kit at ${KIT_DIR}, so it stays where it was"`,
		"            " + kitStaysNotice("the pull failed. Check that the bastion can reach the kit's repository and that the checkout has no commits of its own, "+
			"and then run 'git pull --ff-only' in it."),
		"        fi",
		`    elif [ -d "${KIT_DIR}" ] && [ -n "$(ls -A "${KIT_DIR}" 2>/dev/null)" ]; then`,
		`        log_info "${deployment} kit at ${KIT_DIR} is not a git checkout; leaving it in place"`,
		"    else",
		`        log_info "Cloning ${deployment} genesis kit from ${KIT_REPO}${KIT_BRANCH:+ (branch ${KIT_BRANCH})}"`,
		`        KIT_CLONED=""`,
		`        for KIT_PAUSE in ` + kitClonePauses + `; do`,
		`            if git clone --quiet ${KIT_BRANCH:+-b "$KIT_BRANCH"} "$KIT_REPO" "$KIT_DIR"; then`,
		`                KIT_CLONED=yes`,
		"                break",
		"            fi",
		`            if [ "$KIT_PAUSE" != last ]; then`,
		`                log_warning "Failed to clone ${deployment} kit; trying again in ${KIT_PAUSE} seconds"`,
		`                sleep "$KIT_PAUSE"`,
		"            fi",
		"        done",
		`        if [ -n "$KIT_CLONED" ]; then`,
		`            log_success "${deployment} kit cloned ($(git -C "${KIT_DIR}" rev-parse --short HEAD))"`,
		"        else",
		`            log_warning "Failed to clone ${deployment} kit from $KIT_REPO"`,
		`            KITS_MISSING+=("$deployment")`,
		"            continue",
		"        fi",
		"    fi",
		`    DEV_LINK="${DEPLOYMENTS_ROOT}/${deployment}/dev"`,
		`    mkdir -p "${DEPLOYMENTS_ROOT}/${deployment}"`,
		`    if [ -L "$DEV_LINK" ]; then`,
		`        DEV_TARGET="$(readlink "$DEV_LINK" || true)"`,
		`        DEV_REAL="$(cd "$DEV_LINK" 2>/dev/null && pwd -P || true)"`,
		`        KIT_REAL="$(cd "$KIT_DIR" 2>/dev/null && pwd -P || true)"`,
		`        if [ "$DEV_TARGET" = "$KIT_DIR" ] || { [ -n "$DEV_REAL" ] && [ "$DEV_REAL" = "$KIT_REAL" ]; }; then`,
		`            log_info "${DEV_LINK} already links to ${KIT_DIR}"`,
		"        else",
		`            log_warning "${DEV_LINK} links to ${DEV_TARGET} rather than ${KIT_DIR}, so init leaves it as it is"`,
		"            " + tellOperator("The dev link of the ${deployment} deployment points to another place than the kit that init keeps, so the deployment doesn't use that kit. "+
			"If that isn't on purpose, remove the link, and link dev to that kit's checkout."),
		"        fi",
		`    elif [ -e "$DEV_LINK" ]; then`,
		`        log_warning "${DEV_LINK} is a real directory or file rather than a link to ${KIT_DIR}, so init leaves it as it is"`,
		"        " + tellOperator("The ${deployment} deployment has its own dev file or directory in place of a link to the kit that init keeps, so the deployment doesn't use that kit. "+
			"If that isn't on purpose, move it away, and link dev to that kit's checkout."),
		"    else",
		`        ln -s "$KIT_DIR" "$DEV_LINK"`,
		`        log_info "Linked ${DEV_LINK} -> ${KIT_DIR}"`,
		"    fi",
		"done",
	}
}

// kitStaysNotice tells the operator why init left a kit checkout as it is.
func kitStaysNotice(why string) string {
	return tellOperator("Init didn't update the ${deployment} kit on the bastion, because " + why)
}

// kitClonePauses is the wait in seconds after each failed clone of a kit.
// Its words are the attempts, and the last one is not followed by a wait.
const kitClonePauses = "5 15 last"

// generateMissingKitsBlock fails the phase when a kit could not be cloned. It
// comes after repo-init, so every other repository is set up first. The
// message goes to stderr, whose end the phase's error carries.
func generateMissingKitsBlock() []string {
	return []string{
		`if [ "${#KITS_MISSING[@]}" -gt 0 ]; then`,
		"    {",
		`        echo "Genesis kits missing after 3 attempts each: ${KITS_MISSING[*]}"`,
		`        echo "Their deployment repositories are not set up. Check that the bastion can reach each kit's repository and that its kit_repo and kit_branch are right, then run ocfp init bastion again. It clones what is missing."`,
		"    } >&2",
		"    exit 1",
		"fi",
	}
}

// defaultDeploymentNamesFor returns the ordered default deployment list for the given
// secrets backend. "openbao" (default) replaces "vault" in the list; "vault" restores it.
func defaultDeploymentNamesFor(secretsBackend string) []string {
	secretsName := "openbao"
	if secretsBackend == "vault" {
		secretsName = "vault"
	}

	return []string{
		"bosh",
		secretsName,
		"concourse",
		"cf",
		"blacksmith",
		"shield",
		"prometheus",
		"doomsday",
		"scheduler",
		"autoscaler",
		"jumpbox",
	}
}

func formatShellArray(values []string) string {
	if len(values) == 0 {
		return "()"
	}

	escaped := make([]string, len(values))
	for i, v := range values {
		escaped[i] = fmt.Sprintf("\"%s\"", v)
	}

	return fmt.Sprintf("(%s)", strings.Join(escaped, " "))
}

// formatShellAssoc renders a bash associative-array literal with keys in a
// stable order. Empty values are kept so every key resolves.
func formatShellAssoc(values map[string]string) string {
	if len(values) == 0 {
		return "()"
	}

	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	pairs := make([]string, len(keys))
	for i, k := range keys {
		pairs[i] = fmt.Sprintf("[%s]=%q", k, values[k])
	}

	return fmt.Sprintf("(%s)", strings.Join(pairs, " "))
}

//nolint:funcorder,nonamedreturns // Helper method placed after exported methods; named returns for clarity
func (om *OCFPManager) partitionDeployments(names []string) (dev []string, release []string) {
	resolver := om.resolver()

	for _, name := range names {
		if resolver.IsRelease(name) {
			release = append(release, name)
		} else {
			dev = append(dev, name)
		}
	}

	return dev, release
}

//nolint:funcorder // Helper method placed after exported methods
func (om *OCFPManager) mergeDeploymentNames(defaults []string, configured []string) []string {
	seen := make(map[string]struct{}, len(defaults)+len(configured))
	combined := make([]string, 0, len(defaults)+len(configured))

	for _, name := range defaults {
		if name == "" {
			continue
		}

		if _, ok := seen[name]; ok {
			continue
		}

		seen[name] = struct{}{}
		combined = append(combined, name)
	}

	for _, name := range configured {
		if name == "" {
			continue
		}

		if _, ok := seen[name]; ok {
			continue
		}

		seen[name] = struct{}{}
		combined = append(combined, name)
	}

	return combined
}

// generateGenesisRepoInitScript emits the per-deployment `genesis repo-init`
// loop. The deployment root holds one directory per kit (bosh, cf, openbao,
// ...), and every environment of the bloc lives in that kit's directory, so
// the repo name is the kit name and `deployment_type` in .genesis/config
// follows from it.
//
// repo-init only accepts a bare repository name, creates ./<name> under the
// current directory, and with -f/--force deletes an existing target first.
// The deployment directories already hold operator data (env files, ops/,
// and a dev symlink), so the repo is staged in a private temp directory and
// only its .genesis is moved into place. When the deployment already has a
// .genesis (kits or manifests committed to a deployments repo), only the
// config is added to it. A failed repo-init fails the phase: a warning here
// left a bastion with no .genesis anywhere and a green init.
//
// Release-mode deployments come from the deployments repo, which commits
// .genesis/kits with the pinned kit tarballs but gitignores .genesis/config
// as host-specific. Their repo-init runs with no kit, because -k would
// download the latest release rather than the pinned one, and some kits have
// no release to download at all. The empty dev/ that repo-init creates without a kit
// stays behind in the staging directory.
//
//nolint:funcorder // Helper placed after exported methods
func (om *OCFPManager) generateGenesisRepoInitScript() []string {
	name, email, fallback := om.repoInitGitIdentity()

	lines := []string{
		"# Initialize genesis deployment repos (must exist before env files are written)",
		"# One repo per kit directory. repo-init takes a bare name and creates ./<name>,",
		"# and --force would delete the env files and dev symlink already there, so",
		"# each repo is staged under mktemp and only its .genesis is moved into place.",
		"# --skip-vault defers the secrets provider until the inception step runs.",
		"# Release-mode deployments arrive with .genesis/kits from the deployments repo",
		"# but no .genesis/config, so they get a kit-less repo-init for the config alone.",
		"# repo-init refuses to run without a git identity, so one is exported for the",
		"# genesis invocation alone; the bastion's global git config is left untouched.",
		"",
		"REPO_INIT_GIT_NAME=" + shellSingleQuote(name),
		"REPO_INIT_GIT_EMAIL=" + shellSingleQuote(email),
	}

	if fallback {
		lines = append(lines,
			`log_warning 'Bloc config has no bastion.git.user; genesis will initialize the deployment repos with a placeholder git identity'`,
			`log_warning 'Commits made from the bastion need a real identity: set bastion.git.user.name and bastion.git.user.email, or run git config --global user.name / user.email'`,
			tellOperator("The bloc's config has no bastion.git.user, so new deployment repositories on the bastion get a placeholder git identity. "+
				"Set your own with 'git config --global user.name' and 'git config --global user.email' there before you commit, and set bastion.git.user in the bloc's config."),
		)
	}

	lines = append(lines,
		"",
		`log_info 'Initializing genesis deployment repos'`,
		`for deployment in "${DEV_DEPLOYMENTS[@]}"; do`,
		`    DEPLOY_PATH="${DEPLOYMENTS_ROOT}/${deployment}"`,
		`    KIT_DIR="${KITS_ROOT}/${deployment}"`,
		`    if [ -f "${DEPLOY_PATH}/.genesis/config" ]; then`,
		`        log_info "genesis repo already initialized: ${deployment}"`,
		"        continue",
		"    fi",
		`    if [ ! -d "${KIT_DIR}" ]; then`,
		`        log_info "Kit not staged at ${KIT_DIR}; skipping genesis repo-init for ${deployment}"`,
		"        continue",
		"    fi",
		`    log_info "Running genesis repo-init for ${deployment}"`,
		`    STAGE_DIR=$(mktemp -d)`,
		`    if ! (cd "${STAGE_DIR}" && GIT_AUTHOR_NAME="${REPO_INIT_GIT_NAME}" GIT_AUTHOR_EMAIL="${REPO_INIT_GIT_EMAIL}" genesis repo-init -l "${KIT_DIR}" --skip-vault --no-commit "${deployment}"); then`,
		`        log_error "genesis repo-init failed for ${deployment}"`,
		`        rm -rf "${STAGE_DIR}"`,
		"        exit 1",
		"    fi",
		`    if [ ! -f "${STAGE_DIR}/${deployment}/.genesis/config" ]; then`,
		`        log_error "genesis repo-init wrote no .genesis/config for ${deployment}"`,
		`        rm -rf "${STAGE_DIR}"`,
		"        exit 1",
		"    fi",
		`    mkdir -p "${DEPLOY_PATH}"`,
		`    if [ -d "${DEPLOY_PATH}/.genesis" ]; then`,
		`        mv "${STAGE_DIR}/${deployment}/.genesis/config" "${DEPLOY_PATH}/.genesis/config"`,
		"    else",
		`        mv "${STAGE_DIR}/${deployment}/.genesis" "${DEPLOY_PATH}/.genesis"`,
		"    fi",
		`    if [ ! -e "${DEPLOY_PATH}/dev" ]; then`,
		`        ln -s "${KIT_DIR}" "${DEPLOY_PATH}/dev"`,
		`        log_info "Linked ${DEPLOY_PATH}/dev -> ${KIT_DIR}"`,
		"    fi",
		`    rm -rf "${STAGE_DIR}"`,
		`    log_success "genesis repo-init completed for ${deployment}"`,
		"done",
		"",
		`log_info 'Initializing genesis config for release-mode deployments'`,
		`for deployment in "${RELEASE_DEPLOYMENTS[@]}"; do`,
		`    DEPLOY_PATH="${DEPLOYMENTS_ROOT}/${deployment}"`,
		`    if [ ! -d "${DEPLOY_PATH}" ]; then`,
		"        continue",
		"    fi",
		`    if [ -f "${DEPLOY_PATH}/.genesis/config" ]; then`,
		`        log_info "genesis repo already initialized: ${deployment}"`,
		"        continue",
		"    fi",
		`    log_info "Running genesis repo-init for ${deployment}"`,
		`    STAGE_DIR=$(mktemp -d)`,
		`    if ! (cd "${STAGE_DIR}" && GIT_AUTHOR_NAME="${REPO_INIT_GIT_NAME}" GIT_AUTHOR_EMAIL="${REPO_INIT_GIT_EMAIL}" genesis repo-init --skip-vault --no-commit "${deployment}"); then`,
		`        log_error "genesis repo-init failed for ${deployment}"`,
		`        rm -rf "${STAGE_DIR}"`,
		"        exit 1",
		"    fi",
		`    if [ ! -f "${STAGE_DIR}/${deployment}/.genesis/config" ]; then`,
		`        log_error "genesis repo-init wrote no .genesis/config for ${deployment}"`,
		`        rm -rf "${STAGE_DIR}"`,
		"        exit 1",
		"    fi",
		`    if [ -d "${DEPLOY_PATH}/.genesis" ]; then`,
		`        mv "${STAGE_DIR}/${deployment}/.genesis/config" "${DEPLOY_PATH}/.genesis/config"`,
		"    else",
		`        mv "${STAGE_DIR}/${deployment}/.genesis" "${DEPLOY_PATH}/.genesis"`,
		"    fi",
		`    rm -rf "${STAGE_DIR}"`,
		`    log_success "genesis repo-init completed for ${deployment}"`,
		"done",
		"",
	)

	return lines
}

// repoInitGitIdentity returns the git author identity exported to `genesis
// repo-init`, and whether it is the bloc-derived placeholder. The configured
// bastion.git.user wins when both keys are set; otherwise the placeholder
// names the bloc under the reserved .invalid TLD so it can never route and is
// recognizable as a stand-in if it ever leaks into a commit.
//
//nolint:funcorder,nonamedreturns // Helper placed after exported methods; named returns for clarity
func (om *OCFPManager) repoInitGitIdentity() (name, email string, fallback bool) {
	user := om.config.Bastion.Git.User
	if user.Name != "" && user.Email != "" {
		return user.Name, user.Email, false
	}

	return "ocfp bastion (" + om.config.Name + ")", "ocfp-bastion@" + om.config.Name + ".invalid", true
}

// shellSingleQuote wraps s in single quotes for bash, closing and reopening
// the quotes around any embedded single quote so the value survives verbatim.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

//nolint:funcorder // Helper method placed after exported methods
func (om *OCFPManager) resolver() *deployments.Resolver {
	if om.modes == nil {
		om.modes = deployments.NewResolver(om.config)
	}

	return om.modes
}

// GenerateVaultPopulateScript generates the script for populating vault secrets.
func (om *OCFPManager) GenerateVaultPopulateScript(_ctx context.Context) string {
	lines := make([]string, 0, 32) //nolint:mnd // rough capacity for script sections
	lines = append(lines, "# Vault population")
	lines = append(lines, "")

	lines = append(lines, om.generateOCFPCLILocator()...)
	lines = append(lines, ocfpPlaceFunction()...)
	lines = append(lines, om.generateVaultPopulatePrerequisites()...)
	lines = append(lines, om.generateVaultPreparation()...)
	lines = append(lines, om.generateVaultPopulateExecution()...)

	return strings.Join(lines, "\n")
}

// GenerateGenesisSecretsProvidersScript generates script to configure genesis deployments to use inception vault.
//
//nolint:funlen // shell script generation with line-by-line append is inherently verbose
func (om *OCFPManager) GenerateGenesisSecretsProvidersScript(_ctx context.Context) string {
	lines := make([]string, 0, 71) //nolint:mnd // rough capacity for genesis secrets providers script
	lines = append(lines, "# Configure Genesis secrets providers for deployments")
	lines = append(lines, "")

	lines = append(lines, `DEPLOYMENTS_ROOT="${HOME}/ocfp/deployments"`)
	lines = append(lines, "")

	lines = append(lines, "if [ ! -d \"$DEPLOYMENTS_ROOT\" ]; then")
	lines = append(lines, "    log_warning \"Deployments directory not found: $DEPLOYMENTS_ROOT\"")
	lines = append(lines, "    log_warning 'Skipping genesis secrets-provider configuration'")
	lines = append(lines, "else")
	lines = append(lines, "    log_info 'Configuring Genesis secrets providers for deployments'")
	lines = append(lines, "    ")
	lines = append(lines, "    CONFIGURED_COUNT=0")
	lines = append(lines, "    CLEARED_COUNT=0")
	lines = append(lines, "    KEPT_COUNT=0")
	lines = append(lines, "    SKIPPED_COUNT=0")
	lines = append(lines, "    FAILED_COUNT=0")
	lines = append(lines, "    ")
	lines = append(lines, om.currentSafeTargetSnippet()...)
	lines = append(lines, om.inceptionActiveSnippet()...)
	lines = append(lines, secretsProviderCheckSnippet()...)
	lines = append(lines, "    for deployment_dir in \"$DEPLOYMENTS_ROOT\"/*; do")
	lines = append(lines, "        if [ ! -d \"$deployment_dir\" ]; then")
	lines = append(lines, "            continue")
	lines = append(lines, "        fi")
	lines = append(lines, "        ")
	lines = append(lines, "        if [ ! -d \"$deployment_dir/.genesis\" ]; then")
	lines = append(lines, "            continue")
	lines = append(lines, "        fi")
	lines = append(lines, "        ")
	lines = append(lines, "        deployment_name=$(basename \"$deployment_dir\")")
	lines = append(lines, "        log_info \"Configuring secrets provider for deployment: $deployment_name\"")
	lines = append(lines, "        ")
	lines = append(lines, "        # Change to deployment directory for genesis command context")
	lines = append(lines, "        if ! cd \"$deployment_dir\"; then")
	lines = append(lines, "            log_warning \"  Failed to enter directory: $deployment_dir\"")
	lines = append(lines, "            SKIPPED_COUNT=$((SKIPPED_COUNT + 1))")
	lines = append(lines, "            continue")
	lines = append(lines, "        fi")
	lines = append(lines, "        ")
	lines = append(lines, om.secretsProviderEmbedSnippet()...)
	lines = append(lines, om.secretsProviderRewriteSnippet()...)
	lines = append(lines, "    done")
	lines = append(lines, "    ")
	lines = append(lines, "    # Return to original directory")
	lines = append(lines, "    cd ~ || true")
	lines = append(lines, "    ")
	lines = append(lines, "    # Summary logging")
	lines = append(lines, "    log_info 'Genesis secrets provider configuration summary:'")
	lines = append(lines, "    log_info \"  Configured: $CONFIGURED_COUNT\"")
	lines = append(lines, "    if [ $CLEARED_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_info \"  Cleared: $CLEARED_COUNT\"")
	lines = append(lines, "    fi")
	lines = append(lines, "    if [ $KEPT_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_info \"  Kept: $KEPT_COUNT\"")
	lines = append(lines, "    fi")
	lines = append(lines, "    if [ $SKIPPED_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_info \"  Skipped: $SKIPPED_COUNT\"")
	lines = append(lines, "    fi")
	lines = append(lines, "    if [ $FAILED_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_warning \"  Failed: $FAILED_COUNT\"")
	lines = append(lines, "    fi")
	lines = append(lines, "    ")
	lines = append(lines, "    if [ $FAILED_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_warning 'Some deployments failed to configure - manual intervention may be required'")
	lines = append(lines, "    elif [ $CLEARED_COUNT -gt 0 ] && [ $CONFIGURED_COUNT -eq 0 ]; then")
	lines = append(lines, "        log_success 'Genesis deployments left on the bloc vault (inception provider cleared)'")
	lines = append(lines, "    elif [ $CONFIGURED_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_success 'Genesis secrets providers configured successfully'")
	lines = append(lines, "    elif [ $KEPT_COUNT -gt 0 ]; then")
	lines = append(lines, "        log_success 'Genesis deployments already name the bloc vault'")
	lines = append(lines, "    else")
	lines = append(lines, "        log_info 'No Genesis deployments found to configure'")
	lines = append(lines, "    fi")
	lines = append(lines, "    ")
	lines = append(lines, om.restoreBlocVaultTargetSnippet()...)
	lines = append(lines, "fi")
	lines = append(lines, "")

	return strings.Join(lines, "\n")
}

// secretsProviderEmbedSnippet emits the per-deployment `genesis embed` step.
// Embedding refreshes the deployment's vendored genesis binary so a stale
// embedded version (e.g. 2.8.10) cannot re-exec and silently drop the
// secrets-provider configuration. Non-fatal: a failure is logged and the
// rewrite step still runs.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) secretsProviderEmbedSnippet() []string {
	return []string{
		"        # Heal any stale embedded genesis before touching .genesis/config",
		"        if genesis embed >/dev/null 2>&1; then",
		"            log_info \"  Embedded genesis refreshed for: $deployment_name\"",
		"        else",
		"            log_warning \"  genesis embed failed for $deployment_name (continuing)\"",
		"        fi",
		"        ",
	}
}

// inceptionActiveSnippet decides whether the inception vault is still the
// bloc's source of truth. The inception vault exists only to bootstrap a bloc.
// It is torn down at the end of every init, and it holds nothing once the
// bloc's own vault is up. Genesis 3.2 fails hard when a configured
// secrets_provider is unreachable, so pointing an established bloc's
// deployments at it breaks every manifest render and deploy after an init.
//
// The decision rests on the bloc's own targets, never on safe's current
// target, which belongs to the operator and which anyone can move at any
// time. The bloc vault's <bloc>-mgmt target appears when that vault is
// deployed, long before any secret moves into it, so it wins only once
// `ocfp vault migrate` has recorded the move, or when the bloc's inception
// target is already gone. Otherwise the bloc's <bloc>-inception target,
// which exists from vault inception until teardown, marks a bloc whose
// inception vault still holds its secrets. Both names are
// matched exactly in 'safe targets --json', so a sibling bloc's target
// never counts. Only when no bloc is named does the current target
// still decide, as it did before. safe prints its human reports on stderr,
// so every safe command here is read with 2>&1.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) inceptionActiveSnippet() []string {
	lines := []string{
		"    # The inception vault holds the bloc's secrets until 'ocfp vault",
		"    # migrate' moves them into the bloc's own vault and records the move.",
		"    # That vault's safe target is created when it is deployed, before any",
		"    # secret moves, so the target alone proves nothing: it wins once the",
		"    # move is recorded, or once the inception target is gone. Until then,",
		"    # the bloc's own inception target stays in charge. safe's *current*",
		"    # target decides nothing for a named bloc, because it belongs to the",
		"    # operator and anyone can move it; ocfp registers its own targets",
		"    # without selecting them.",
		"    # safe prints its target reports on stderr, hence the 2>&1 below.",
		"    # grep reads all of safe's output rather than quitting at the first",
		"    # match with -q, so safe never dies of SIGPIPE and fails the pipeline",
		"    # under pipefail.",
		"    BLOC_VAULT_TARGET=\"\"",
		"    BLOC_INCEPTION_TARGET=\"\"",
		"    # A record that cannot be read ends the phase, because either choice",
		"    # could point the deployments at the wrong vault.",
		"    BLOC_VAULT_MIGRATED=no",
		"    if [ -n \"${OCFP_BLOC:-}\" ]; then",
		"        BLOC_VAULT_TARGET=\"${OCFP_BLOC}-mgmt\"",
		"        BLOC_INCEPTION_TARGET=\"${OCFP_BLOC}-inception\"",
	}

	lines = append(lines, blocMarkerSnippet("        ")...)

	return append(lines,
		`        if [ -n "$BLOC_MARKER_FAULT" ]; then`,
		`            log_error "$BLOC_MARKER_FAULT, so ocfp cannot tell which vault the deployments of bloc ${OCFP_BLOC} use; no deployment was changed"`,
		"            exit 1",
		"        fi",
		"    fi",
		"    ",
		"    INCEPTION_ACTIVE=no",
		"    INCEPTION_TARGET=\"\"",
		`    if [ -n "$BLOC_VAULT_TARGET" ] && ocfp_safe_has_target "$BLOC_VAULT_TARGET" &&`,
		`        { [ "$BLOC_VAULT_MIGRATED" = yes ] || ! ocfp_safe_has_target "$BLOC_INCEPTION_TARGET"; }; then`,
		"        log_info \"Bloc vault $BLOC_VAULT_TARGET is authoritative; clearing any inception secrets provider\"",
		"    elif [ -n \"$BLOC_INCEPTION_TARGET\" ]; then",
		`        if ocfp_safe_has_target "$BLOC_INCEPTION_TARGET"; then`,
		"            INCEPTION_ACTIVE=yes",
		"            INCEPTION_TARGET=\"$BLOC_INCEPTION_TARGET\"",
		"            log_info \"Inception vault $INCEPTION_TARGET is still registered; configuring deployments to use it\"",
		"        else",
		"            log_info 'No bloc vault or inception target found; leaving deployments on the system-targeted vault'",
		"        fi",
		"    else",
		"        # No bloc is named, so the current target is all there is to go on.",
		"        CURRENT_VAULT_TARGET=\"$(ocfp_current_safe_target)\"",
		"        case \"$CURRENT_VAULT_TARGET\" in",
		"            *inception*)",
		"                INCEPTION_ACTIVE=yes",
		"                INCEPTION_TARGET=\"$CURRENT_VAULT_TARGET\"",
		"                log_info \"Inception vault $INCEPTION_TARGET is the current target; configuring deployments to use it\"",
		"                ;;",
		"            *)",
		"                log_info 'No bloc vault target found; leaving deployments on the system-targeted vault'",
		"                ;;",
		"        esac",
		"    fi",
		"    ",
	)
}

// currentSafeTargetSnippet defines ocfp_safe_has_target, which the gate and
// the restore call, ocfp_current_safe_target, which both call, and
// ocfp_safe_nothing_current, which the restore calls. The script emits them
// once, ahead of the gate, because a second definition makes
// shellcheck read a call as a call to a function that is only defined later.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) currentSafeTargetSnippet() []string {
	return []string{
		"    # Matches a target by its whole name, as a fixed string, so a bloc name's",
		"    # dots and stars match only themselves and never another bloc's target.",
		"    # grep -o pulls out each \"name\" pair wherever it sits, so the match holds",
		"    # whether safe prints its JSON indented or all on one line. SAFE_TARGET",
		"    # is dropped, because safe refuses to list targets when it names one",
		"    # that safe does not know.",
		"    ocfp_safe_has_target() {",
		"        env -u SAFE_TARGET safe targets --json 2>&1 | grep -o '\"name\"[[:space:]]*:[[:space:]]*\"[^\"]*\"' | sed 's/^\"name\"[[:space:]]*:[[:space:]]*\"\\(.*\\)\"$/\\1/' | grep -Fx -- \"$1\" >/dev/null",
		"    }",
		"    # Prints the name of safe's current target, or nothing. It never fails:",
		"    # 'safe target' exits non-zero when the rc file names a target that is",
		"    # gone, when the rc file can't be parsed, when SAFE_TARGET names an",
		"    # unknown target, and when safe isn't installed, and a failing command",
		"    # substitution would end this phase under set -e. SAFE_TARGET is",
		"    # dropped so the rc file's own current target is the one reported.",
		"    ocfp_current_safe_target() {",
		"        local report",
		"        report=\"$(env -u SAFE_TARGET safe target 2>&1)\" || return 0",
		"        printf '%s\\n' \"$report\" | sed -n 's/^Currently targeting \\(.*\\) at .*$/\\1/p' | head -n 1 || true",
		"    }",
		"    # Succeeds only when safe says plainly that no target is current. Any",
		"    # doubt, such as safe failing, a stale rc file, or a report it can't",
		"    # read, counts as a target being current, so the operator's choice is",
		"    # never overwritten. Callers test it in an if, so its failure never",
		"    # trips set -e, and it matches with case rather than a pipe, so",
		"    # pipefail has nothing to see. SAFE_TARGET is dropped, as above.",
		"    ocfp_safe_nothing_current() {",
		"        local report",
		"        report=\"$(env -u SAFE_TARGET safe target 2>&1)\" || return 1",
		"        case \"$report\" in",
		"            *'Currently targeting '*) return 1 ;;",
		"            *'No Vault currently targeted'*) return 0 ;;",
		"        esac",
		"        return 1",
		"    }",
	}
}

// restoreBlocVaultTargetSnippet selects the bloc vault's target once the
// inception work is done and that target is registered. It selects it when
// safe has no current target at all, as on a fresh bastion or after the
// inception target was deleted, and when the current target is exactly the
// bloc's own inception target, which an older ocfp always selected and which
// stops holding the truth once the bloc vault is up. Then every later genesis
// command reads the bloc's secrets from its own vault. Any other target the
// operator chose, the bloc vault's own and a sibling's inception target
// included, is never switched or cleared. It calls the helpers the script
// defines ahead of the gate, and it reads BLOC_VAULT_TARGET,
// BLOC_INCEPTION_TARGET, and INCEPTION_ACTIVE, which the gate sets.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) restoreBlocVaultTargetSnippet() []string {
	return []string{
		"    if [ \"$INCEPTION_ACTIVE\" != yes ] && [ -n \"$BLOC_VAULT_TARGET\" ]; then",
		"        if ! ocfp_safe_has_target \"$BLOC_VAULT_TARGET\"; then",
		"            log_info \"safe has no target $BLOC_VAULT_TARGET for the bloc vault yet; selecting nothing\"",
		"        elif [ -n \"${BLOC_INCEPTION_TARGET:-}\" ] && [ \"$(ocfp_current_safe_target)\" = \"$BLOC_INCEPTION_TARGET\" ]; then",
		"            if env -u SAFE_TARGET safe target \"$BLOC_VAULT_TARGET\" >/dev/null 2>&1; then",
		"                log_success \"Moved safe's current target from $BLOC_INCEPTION_TARGET to $BLOC_VAULT_TARGET, now that the bloc vault holds the bloc's secrets\"",
		"            else",
		"                log_warning \"Could not select safe target $BLOC_VAULT_TARGET; $BLOC_INCEPTION_TARGET is still current\"",
		"            fi",
		"        elif ! ocfp_safe_nothing_current; then",
		"            RESTORE_CURRENT=\"$(ocfp_current_safe_target)\"",
		"            if [ -n \"$RESTORE_CURRENT\" ]; then",
		"                log_info \"safe's current target is $RESTORE_CURRENT; leaving it as it is\"",
		"            else",
		"                RESTORE_REPORT=\"$(env -u SAFE_TARGET safe target 2>&1 | head -n 1 || true)\"",
		"                log_warning \"Could not tell which safe target is current (${RESTORE_REPORT:-safe printed nothing}); leaving it as it is\"",
		"            fi",
		"        elif env -u SAFE_TARGET safe target \"$BLOC_VAULT_TARGET\" >/dev/null 2>&1; then",
		"            log_success \"No safe target was current; selected $BLOC_VAULT_TARGET\"",
		"        else",
		"            log_warning \"Could not select safe target $BLOC_VAULT_TARGET\"",
		"        fi",
		"    fi",
		"    ",
	}
}

// secretsProviderClearSnippet removes the deployment's secrets_provider block so
// genesis falls back to the system-targeted vault. `genesis secrets-provider -c`
// is the supported way to do this; a graft merge of a `(( prune ))` fragment
// covers a genesis too old to offer the flag. A provider that names the bloc's
// own vault stays.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) secretsProviderClearSnippet() []string {
	return append(secretsProviderKeepSnippet(), []string{
		"            if ! grep -q '^secrets_provider:' \"$GENESIS_CONFIG\" 2>/dev/null; then",
		"                log_info \"  Already on the bloc vault: $deployment_name\"",
		"                CLEARED_COUNT=$((CLEARED_COUNT + 1))",
		"                continue",
		"            fi",
		"            ",
		"            if genesis secrets-provider -c >/dev/null 2>&1; then",
		"                log_success \"  Cleared inception secrets provider for: $deployment_name\"",
		"                CLEARED_COUNT=$((CLEARED_COUNT + 1))",
		"            else",
		"                prune_fragment=\"$(mktemp)\"",
		"                printf 'secrets_provider: (( prune ))\\n' > \"$prune_fragment\"",
		"                if graft merge \"$GENESIS_CONFIG\" \"$prune_fragment\" > \"${GENESIS_CONFIG}.tmp\" 2>/dev/null && mv \"${GENESIS_CONFIG}.tmp\" \"$GENESIS_CONFIG\"; then",
		"                    log_success \"  Cleared inception secrets provider (graft) for: $deployment_name\"",
		"                    CLEARED_COUNT=$((CLEARED_COUNT + 1))",
		"                else",
		"                    rm -f \"${GENESIS_CONFIG}.tmp\"",
		"                    log_warning \"  Failed to clear secrets provider for: $deployment_name\"",
		"                    " + tellOperator("Init couldn't take the inception vault out of the ${deployment_name} deployment's settings, so Genesis still looks for its secrets there. "+
			"Run 'genesis secrets-provider -c' in that deployment's directory on the bastion."),
		"                    FAILED_COUNT=$((FAILED_COUNT + 1))",
		"                fi",
		"                rm -f \"$prune_fragment\"",
		"            fi",
		"            continue",
	}...)
}

// secretsProviderRewriteSnippet points the deployment's .genesis/config at the
// bloc inception vault while that vault is the bloc's source of truth.
//
// `genesis secrets-provider <alias>` is the primary path: genesis owns the
// config schema, resolves the alias against the safe targets on the bastion,
// and writes url, insecure, namespace, alias, and strongbox itself. It needs
// no live vault to write the block. The embedded genesis is refreshed just
// before this runs, so the re-exec that once dropped the write to a stale
// binary cannot recur.
//
// If genesis refuses, a graft merge of a small fragment writes the same block
// with the alias safe reports and the port the bastion's own ocfp resolves for
// the inception vault, so the rewritten config cannot point at a port nothing
// is listening on. graft is in the bastion required-tools set; no other YAML
// tool is involved.
//
//nolint:funcorder // helper placed after the exported method that uses it
func (om *OCFPManager) secretsProviderRewriteSnippet() []string {
	// Resolved the same way the bastion's own ocfp resolves it when starting
	// the vault. A literal here is what let the two diverge.
	url := fmt.Sprintf("http://127.0.0.1:%d", config.BlocInceptionVaultPort(om.config))

	lines := []string{
		"        GENESIS_CONFIG=\".genesis/config\"",
		"        if [ ! -f \"$GENESIS_CONFIG\" ]; then",
		"            log_warning \"  No .genesis/config for $deployment_name; skipping\"",
		"            " + tellOperator("The ${deployment_name} deployment has no Genesis config file, so init left it out when it set the secrets providers. "+
			"If the bloc uses that deployment, set it up again with 'genesis repo-init' on the bastion."),
		"            SKIPPED_COUNT=$((SKIPPED_COUNT + 1))",
		"            continue",
		"        fi",
		"        ",
		"        if [ \"$INCEPTION_ACTIVE\" != yes ]; then",
	}

	lines = append(lines, om.secretsProviderClearSnippet()...)

	return append(lines, []string{
		"        fi",
		"        ",
		"        if genesis secrets-provider \"$INCEPTION_TARGET\" >/dev/null 2>&1 && grep -q '^secrets_provider:' \"$GENESIS_CONFIG\" 2>/dev/null; then",
		"            log_success \"  Secrets provider set to $INCEPTION_TARGET for: $deployment_name\"",
		"            CONFIGURED_COUNT=$((CONFIGURED_COUNT + 1))",
		"        else",
		"            log_warning \"  genesis secrets-provider $INCEPTION_TARGET failed for $deployment_name; merging the block with graft\"",
		"            sp_fragment=\"$(mktemp)\"",
		"            printf 'secrets_provider:\\n  alias: %s\\n  insecure: false\\n  namespace: \"\"\\n  strongbox: true\\n  url: %s\\n' \"$INCEPTION_TARGET\" '" + url + "' > \"$sp_fragment\"",
		"            if graft merge \"$GENESIS_CONFIG\" \"$sp_fragment\" > \"${GENESIS_CONFIG}.tmp\" 2>/dev/null && mv \"${GENESIS_CONFIG}.tmp\" \"$GENESIS_CONFIG\"; then",
		"                log_success \"  Secrets provider set to $INCEPTION_TARGET (graft) for: $deployment_name\"",
		"                CONFIGURED_COUNT=$((CONFIGURED_COUNT + 1))",
		"            else",
		"                rm -f \"${GENESIS_CONFIG}.tmp\"",
		"                log_warning \"  Failed to configure secrets provider for: $deployment_name\"",
		"                " + tellOperator("Init couldn't point the ${deployment_name} deployment at the bloc's inception vault, so Genesis may not find its secrets. "+
			"Run 'genesis secrets-provider ${INCEPTION_TARGET}' in that deployment's directory on the bastion."),
		"                FAILED_COUNT=$((FAILED_COUNT + 1))",
		"            fi",
		"            rm -f \"$sp_fragment\"",
		"        fi",
	}...)
}

// GenerateOCFPToolVerificationScript generates script to verify required tools after bastion-init.
// vault is always required (the inception vault runs on it regardless of the
// bloc's secrets backend); ruby is required by `bosh create-env` ERB rendering.
func (om *OCFPManager) GenerateOCFPToolVerificationScript(_ctx context.Context) string {
	requiredTools := []string{"safe", "bao", "vault", "bosh", "cf", "credhub", "uaa", "graft", "spruce", "yq", "go", "genesis", "ruby"}

	lines := make([]string, 0, scriptBufferOCFPBase+scriptBufferOCFPPerTool*len(requiredTools))

	lines = append(lines, "# Verify bastion-init prerequisites")
	lines = append(lines, "")

	// tools declared above for capacity

	lines = append(lines, "log_info 'Verifying bastion-init prerequisites'")
	lines = append(lines, "ALL_TOOLS_FOUND=true")
	lines = append(lines, "")

	for _, tool := range requiredTools {
		lines = append(lines, fmt.Sprintf("if command -v %s >/dev/null 2>&1; then", tool))
		lines = append(lines, fmt.Sprintf("    log_info '%s found'", tool))
		lines = append(lines, "else")
		lines = append(lines, fmt.Sprintf("    log_warning '%s not found'", tool))
		lines = append(lines, "    ALL_TOOLS_FOUND=false")
		lines = append(lines, "fi")
	}

	lines = append(lines, "")
	lines = append(lines, "if [ \"$ALL_TOOLS_FOUND\" = \"true\" ]; then")
	lines = append(lines, "    log_success 'All required tools are available'")
	lines = append(lines, "else")
	lines = append(lines, "    log_error 'Some required tools are missing'")
	lines = append(lines, "    log_error 'Please ensure bastion-init provisioning completed successfully'")
	lines = append(lines, "fi")
	lines = append(lines, "")

	return strings.Join(lines, "\n")
}

// GenerateScriptCommandVerificationScript ensures script command is available.
func (om *OCFPManager) GenerateScriptCommandVerificationScript(_ctx context.Context) string {
	lines := make([]string, 0, scriptBufferOCFP1)

	lines = append(lines, "# Verify script command availability")
	lines = append(lines, "")

	lines = append(lines, "if command -v script >/dev/null 2>&1; then")
	lines = append(lines, "    log_success 'script command already available'")
	lines = append(lines, "else")
	lines = append(lines, "    log_info 'Installing script command (bsdutils package)'")
	lines = append(lines, "    sudo apt-get update -qq")
	lines = append(lines, "    sudo apt-get install -y bsdutils")
	lines = append(lines, "    if command -v script >/dev/null 2>&1; then")
	lines = append(lines, "        log_success 'script command installed successfully'")
	lines = append(lines, "    else")
	lines = append(lines, "        log_error 'Failed to install script command'")
	lines = append(lines, "        log_warning 'script command may be required for some operations'")
	lines = append(lines, "    fi")
	lines = append(lines, "fi")
	lines = append(lines, "")

	return strings.Join(lines, "\n")
}

// GenerateHostnameVerificationScript verifies hostname configuration.
func (om *OCFPManager) GenerateHostnameVerificationScript(_ctx context.Context) string {
	lines := make([]string, 0, scriptBufferOCFP2)

	lines = append(lines, "# Hostname verification")
	lines = append(lines, "")

	lines = append(lines, "if [ -n \"$OCFP_BLOC\" ]; then")
	lines = append(lines, "")

	lines = append(lines, "EXPECTED_HOSTNAME=\"${OCFP_BLOC}-bastion\"")
	lines = append(lines, "CURRENT_HOSTNAME=$(hostname)")
	lines = append(lines, "")

	lines = append(lines, "if [ \"$CURRENT_HOSTNAME\" = \"$EXPECTED_HOSTNAME\" ]; then")
	lines = append(lines, "    log_success \"Hostname correctly set to $EXPECTED_HOSTNAME\"")
	lines = append(lines, "else")
	lines = append(lines, "    log_info \"Verifying hostname configuration\"")
	lines = append(lines, "    log_info \"Current hostname: $CURRENT_HOSTNAME\"")
	lines = append(lines, "    log_info \"Expected hostname: $EXPECTED_HOSTNAME\"")
	lines = append(lines, "    ")
	lines = append(lines, "    # Check hostname file")
	lines = append(lines, "    if [ -f \"/etc/hostname\" ]; then")
	lines = append(lines, "        FILE_HOSTNAME=$(cat /etc/hostname)")
	lines = append(lines, "        if [ \"$FILE_HOSTNAME\" = \"$EXPECTED_HOSTNAME\" ]; then")
	lines = append(lines, "            log_success 'Hostname file configured correctly'")
	lines = append(lines, "        else")
	lines = append(lines, "            log_warning \"Hostname file has different value: $FILE_HOSTNAME\"")
	lines = append(lines, "        fi")
	lines = append(lines, "    fi")
	lines = append(lines, "    ")
	lines = append(lines, "    # Check /etc/hosts")
	lines = append(lines, "    if grep -q \"$EXPECTED_HOSTNAME\" /etc/hosts; then")
	lines = append(lines, "        log_success 'Hostname found in /etc/hosts'")
	lines = append(lines, "    else")
	lines = append(lines, "        log_warning 'Hostname not found in /etc/hosts'")
	lines = append(lines, "    fi")
	lines = append(lines, "fi")
	lines = append(lines, "else")
	lines = append(lines, "    log_info 'No OCFP_BLOC provided, skipping hostname verification'")
	lines = append(lines, "fi")
	lines = append(lines, "")

	return strings.Join(lines, "\n")
}

// GenerateEnvironmentLoggingScript generates detailed environment logging.
func (om *OCFPManager) GenerateEnvironmentLoggingScript(_ctx context.Context) string {
	lines := make([]string, 0, scriptBufferOCFP2)

	lines = append(lines, "# Environment information logging")
	lines = append(lines, "")

	lines = append(lines, om.generateSystemInfoLogging()...)
	lines = append(lines, om.generateDiskSpaceLogging()...)
	lines = append(lines, om.generateEnvironmentVariableLogging()...)

	return strings.Join(lines, "\n")
}

// generateVaultInceptionExecution runs `ocfp vault inception` on the bastion
// and, once it succeeds, selects the bloc's inception target when safe has
// no current target at all. ocfp registers that target without selecting it,
// so on a fresh bastion nothing would be current through bootstrap, and bare
// safe commands would reach no vault. A target the operator chose stays
// current, and when safe cannot say what is current nothing is selected.
func (om *OCFPManager) generateVaultInceptionExecution() []string {
	lines := []string{"# Helpers that read safe's targets without changing them"}
	lines = append(lines, om.currentSafeTargetSnippet()...)

	return append(lines, []string{
		"# Run vault inception using OCFP CLI binary on bastion",
		"if [ -n \"$OCFP_CLI_PATH\" ]; then",
		"    # Source Linuxbrew environment for vault, safe, and other brew-installed tools",
		"    if [ -x /home/linuxbrew/.linuxbrew/bin/brew ]; then",
		"        eval \"$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)\"",
		"    fi",
		"    export PATH=\"/usr/local/bin:${PATH}\"",
		"    ",
		"    # Ensure TERM/TERMINFO for tmux in non-PTY SSH",
		"    if [ -d /home/linuxbrew/.linuxbrew/share/terminfo ]; then",
		"        export TERMINFO_DIRS=\"${TERMINFO_DIRS:+${TERMINFO_DIRS}:}/home/linuxbrew/.linuxbrew/share/terminfo:/usr/share/terminfo:/lib/terminfo\"",
		"    fi",
		"    if [ -z \"$TERM\" ] || ! infocmp \"$TERM\" >/dev/null 2>&1; then",
		"        for t in xterm-256color screen-256color screen xterm dumb; do",
		"            if infocmp \"$t\" >/dev/null 2>&1; then export TERM=\"$t\"; break; fi",
		"        done",
		"    fi",
		"    ",
		fmt.Sprintf("    VAULT_PORT=%d", config.BlocInceptionVaultPort(om.config)),
		"    VAULT_ADDR=\"http://127.0.0.1:${VAULT_PORT}\"",
		"    ",
		"    # Always run ocfp, even when a vault already answers. ocfp checks that",
		"    # a running vault's keys are saved, recovers them or fails when they",
		"    # are not, and leaves a healthy vault running.",
		"    log_info 'Running vault inception via OCFP CLI'",
		"    INCEPTION_ARGS=(vault inception)",
		"    if [ -n \"${OCFP_BLOC:-}\" ]; then",
		"        INCEPTION_ARGS+=(\"--bloc\" \"${OCFP_BLOC}\")",
		"    fi",
		"    if PATH=\"/usr/local/bin:${PATH}\" \"${OCFP_CLI_PATH}\" \"${INCEPTION_ARGS[@]}\"; then",
		"        log_success 'Vault inception completed successfully'",
		"        export VAULT_ADDR",
		"        # ocfp registers the bloc's target without selecting it, so a fresh",
		"        # bastion has nothing current. Select the bloc's target only then;",
		"        # any target the operator chose stays current.",
		"        if [ -n \"${OCFP_BLOC:-}\" ]; then",
		"            if ! ocfp_safe_has_target \"${OCFP_BLOC}-inception\"; then",
		"                log_warning \"safe has no target ${OCFP_BLOC}-inception after vault inception; selecting nothing\"",
		"            elif ocfp_safe_nothing_current; then",
		"                if env -u SAFE_TARGET safe target \"${OCFP_BLOC}-inception\" >/dev/null 2>&1; then",
		"                    log_success \"No safe target was current; selected ${OCFP_BLOC}-inception\"",
		"                else",
		"                    log_warning \"Could not select safe target ${OCFP_BLOC}-inception\"",
		"                fi",
		"            fi",
		"        fi",
		"    else",
		"        VAULT_INCEPTION_EXIT=$?",
		"        log_error \"Vault inception failed with exit code ${VAULT_INCEPTION_EXIT}\"",
		"        exit \"${VAULT_INCEPTION_EXIT}\"",
		"    fi",
		"else",
		"    log_error 'OCFP CLI not found at expected locations'",
		"    log_error 'Cannot proceed without vault initialization'",
		"    exit 1",
		"fi",
		"",
	}...)
}

func (om *OCFPManager) generateVaultPopulatePrerequisites() []string {
	return []string{
		"# Check prerequisites for vault populate",
		"if [ -z \"$OCFP_CLI_PATH\" ]; then",
		"    echo '" + populateOCFPMarker + ocfpNowhere + "'",
		"    log_warning 'OCFP CLI not found, skipping vault populate'",
		"elif [ -z \"$OCFP_BLOC\" ] || [ -z \"$OCFP_PROVIDER\" ]; then",
		"    log_warning 'Missing required environment variables for vault populate'",
		"    log_warning \"OCFP_BLOC: ${OCFP_BLOC:-not set}\"",
		"    log_warning \"OCFP_PROVIDER: ${OCFP_PROVIDER:-not set}\"",
		"    " + tellOperator("Init skipped vault populate, because the bloc's name or provider isn't set, so vault may lack what it writes. "+
			"Set both in the bloc's config, and then run 'ocfp vault populate' for the bloc on the bastion."),
		"else",
		"    log_info \"Running vault populate for bloc: $OCFP_BLOC\"",
		"",
	}
}

func (om *OCFPManager) generateOCFPCLILocator() []string {
	return []string{
		"# Locate OCFP CLI",
		"OCFP_LOCATIONS=(",
		"    \"${HOME}/ocfp/cli/bin/ocfp\"",
		"    \"${HOME}/ocfp/cli/ocfp\"",
		"    \"${HOME}/ocfp/ocfp-cli/bin/ocfp\"",
		"    \"/usr/local/bin/ocfp\"",
		")",
		"",
		"OCFP_CLI_PATH=\"\"",
		"for location in \"${OCFP_LOCATIONS[@]}\"; do",
		"    if [ -x \"$location\" ]; then",
		"        OCFP_CLI_PATH=\"$location\"",
		"        log_info \"Found OCFP CLI at: $location\"",
		"        break",
		"    fi",
		"done",
		"",
		"if [ -z \"$OCFP_CLI_PATH\" ]; then",
		"    log_warning 'OCFP CLI not found - some operations may be skipped'",
		"fi",
		"",
	}
}

// generateVaultPreparation waits for the vault and resolves the bloc's own
// safe target, which the populate check reads through. It asks whether the
// bloc's target is registered, not which target is current, because the
// current target belongs to the operator.
func (om *OCFPManager) generateVaultPreparation() []string {
	lines := []string{
		"# Wait for vault to settle",
		"log_info 'Waiting for vault to settle...'",
		"sleep 3",
		"",
	}
	lines = append(lines, blocSafeTargetSnippet("")...)

	return append(lines,
		"if [ -n \"$BLOC_SAFE_TARGET\" ]; then",
		"    log_info \"Vault is registered as safe target $BLOC_SAFE_TARGET\"",
		"else",
		"    log_warning 'Vault may not be properly initialized yet'",
		"    log_warning \"${BLOC_MARKER_FAULT:-No safe target is registered for bloc ${OCFP_BLOC:-}}\"",
		"    if [ -n \"$BLOC_MARKER_FAULT\" ]; then",
		"        "+tellOperator("Init can't tell which vault holds bloc ${OCFP_BLOC}'s secrets, because it can't read ocfp's record of their move to the bloc's own vault. "+
			"Check ocfp's state directory on the bastion, which the login must be able to read."),
		"    else",
		"        "+tellOperator("safe on the bastion has no target for bloc ${OCFP_BLOC}'s vault, so init can't check what vault populate wrote. "+
			"If the bloc still uses its inception vault, run 'ocfp vault inception --bloc ${OCFP_BLOC}' on the bastion, which registers the target."),
		"    fi",
		"fi",
		"",
	)
}

func (om *OCFPManager) generateVaultPopulateExecution() []string {
	return append(populateOCFPMarkerLines(),
		"    # Execute vault populate",
		`    VAULT_ARGS=("vault" "populate")`,
		"    if [ -n \"${OCFP_BLOC}\" ]; then",
		`        VAULT_ARGS+=("--bloc" "${OCFP_BLOC}")`,
		"    fi",
		"    ",
		"    log_info \"Running: ${OCFP_CLI_PATH} ${VAULT_ARGS[*]}\"",
		`    "${OCFP_CLI_PATH}" "${VAULT_ARGS[@]}"`,
		"    VAULT_EXIT=$?",
		"    ",
		"    if [ $VAULT_EXIT -eq 0 ]; then",
		"        log_success 'Vault populate completed successfully'",
		"        ",
		"        # Verify vault populate results",
		"        log_info 'Verifying vault populate...'",
		"        VERIFY_OUTPUT=$(ocfp_bloc_safe tree \"secret/config/${OCFP_BLOC}\" 2>&1 | head -10 || echo 'verification-failed')",
		"        if grep -q 'secret/config' <<<\"$VERIFY_OUTPUT\"; then",
		"            log_success 'Vault populate verification passed'",
		"            log_info \"Found paths in vault: $(echo \"$VERIFY_OUTPUT\" | head -3)\"",
		"        else",
		"            log_warning 'Could not verify vault populate results'",
		"            # With no target of the bloc's, the operator has heard why already",
		"            if [ -n \"$BLOC_SAFE_TARGET\" ]; then",
		"                "+tellOperator("Init couldn't find bloc ${OCFP_BLOC}'s settings in vault after vault populate. "+
			"Run 'ocfp vault populate --bloc ${OCFP_BLOC}' on the bastion, and read what it prints."),
		"            fi",
		"        fi",
		"    else",
		"        log_error \"Vault populate failed with exit code $VAULT_EXIT\"",
		"        log_warning 'Continuing without vault populate. You may need to run \"ocfp vault populate\" manually later.'",
		"    fi",
		"fi",
		"",
	)
}

func (om *OCFPManager) generateSystemInfoLogging() []string {
	return []string{
		"log_info 'Environment Details:'",
		"log_info \"  Hostname: $(hostname -f 2>/dev/null || hostname)\"",
		"log_info \"  Kernel: $(uname -r)\"",
		"log_info \"  Distribution: $(lsb_release -d 2>/dev/null | cut -f2 || grep PRETTY_NAME /etc/os-release | cut -d= -f2)\"",
		"log_info \"  CPU count: $(nproc)\"",
		"log_info \"  Memory: $(free -h | grep Mem | awk '{print $2}')\"",
		"log_info \"  Current user: $USER (UID: $(id -u))\"",
		"log_info \"  Home directory: $HOME\"",
		"",
	}
}

func (om *OCFPManager) generateDiskSpaceLogging() []string {
	return []string{
		"# Log disk space",
		"log_info 'Disk space:'",
		"df -h / /opt 2>/dev/null | grep '^/' | while read filesystem size used avail percent mount; do",
		"    log_info \"  $mount: $used/$size ($percent)\"",
		"done",
		"",
	}
}

func (om *OCFPManager) generateEnvironmentVariableLogging() []string {
	return []string{
		"# Log OCFP-related environment variables",
		"log_info 'OCFP-related environment variables:'",
		"env | grep -E '^(OCFP|STACKIT|GENESIS|VAULT|SAFE|BOSH|GO)' | sort | while read envvar; do",
		"    log_info \"  $envvar\"",
		"done",
		"",
	}
}
