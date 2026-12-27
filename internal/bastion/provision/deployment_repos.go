package provision

import (
	"context"
	"strings"
)

// deploymentGitignore is what ocfp puts in the .gitignore of a deployment
// repository it makes. Its first line marks the block, so it is added once.
const deploymentGitignore = `# ocfp init bastion added these lines when it made this directory a git repository.
# Genesis keeps manifests, deploy state, kits, and this host's own settings here,
# and they can hold secrets.
/.genesis/
# The link to the kit's checkout on this bastion.
/dev
# Files that hold secrets.
creds.yml
*-creds.yml
secrets.yml
*-secrets.yml
vars-store.yml
*-vars-store.yml
state.json
*-state.json
*.key
*.pem
*.p12
*.pfx
id_rsa*
id_ecdsa*
id_ed25519*
.env
.env.*
.envrc
.saferc
.svtoken
.vault-token
# A repository that ocfp was still making when it was stopped.
.git-ocfp.*`

// GenerateDeploymentReposScript generates the script that makes a git
// repository of each deployment directory that is not in one. The configure
// script holds the same block. This one stands alone, for a bastion that was
// provisioned before ocfp made the repositories.
func (om *OCFPManager) GenerateDeploymentReposScript(_ctx context.Context) string {
	return strings.Join([]string{
		"# OCFP deployment repositories",
		"",
		strings.Join(om.generateOCFPCLILocator(), "\n"),
		`DEPLOYMENTS_ROOT="${HOME}/ocfp/deployments"`,
		"",
		strings.Join(om.generateDeploymentReposBlock(), "\n"),
	}, "\n")
}

// generateDeploymentReposBlock makes a git repository, with a first commit,
// of each directory under DEPLOYMENTS_ROOT that holds .genesis. genesis
// repo-init makes one too, but in the staging directory, of which only
// .genesis is moved into place, and the environment file editor can save a
// file only in a repository.
//
// A directory that is a repository, or sits inside one, is never touched.
// The commit takes .gitignore and the env and ops files that the editor
// lists, and nothing else, so a file that nobody thought of stays out. An
// env file that holds a literal secret stays out too, with a warning, and
// the bastion's own ocfp decides that with the editor's rules. With no ocfp
// that can decide it, no repository is made, because a later run would find
// one with no env file in it and leave it so.
//
// The repository is built beside its place and renamed into it once it has
// its commit, so a run that is cut short leaves nothing that looks finished.
// It gets no remote, the global git config is never written, and a failure
// is a warning.
func (om *OCFPManager) generateDeploymentReposBlock() []string {
	name, email, fallback := om.repoInitGitIdentity()

	// The placeholder stays out of the repository's config, where it would
	// win over the identity a person sets for themselves later.
	keep := "yes"
	if fallback {
		keep = "no"
	}

	return []string{
		"# Make each deployment directory a git repository",
		"DEPLOYMENT_GIT_NAME=" + shellSingleQuote(name),
		"DEPLOYMENT_GIT_EMAIL=" + shellSingleQuote(email),
		"DEPLOYMENT_GIT_KEEP=" + keep,
		"DEPLOYMENT_GITIGNORE=" + shellSingleQuote(deploymentGitignore),
		strings.Join(ocfpPlaceFunction(), "\n"),
		deploymentReposFunctions,
		deploymentReposLoop,
		"",
	}
}

// deploymentReposFunctions are the functions of the block. The bodies in
// parentheses run in a subshell, so what they set and unset stays there. Their
// callers test them, which turns set -e off inside, so each step names its
// own failure.
const deploymentReposFunctions = `
# Succeeds when the directory is a repository or sits inside one, and when it
# cannot tell. Any .git counts, even one that git cannot read.
ocfp_in_a_repo() (
    unset "${!GIT_@}"
    cd -P -- "$1" || exit 0
    git rev-parse --git-dir >/dev/null 2>&1 && exit 0
    dir="$(pwd -P)"
    while true; do
        if [ -e "${dir%/}/.git" ] || [ -L "${dir%/}/.git" ]; then
            exit 0
        fi
        [ "$dir" = / ] && exit 1
        dir="$(dirname -- "$dir")"
    done
)

# Asks the bastion's ocfp about the env files. It never prints the answer.
ocfp_envfiles() {
    DEPLOYMENTS_DIR="$DEPLOYMENTS_ROOT" "$OCFP_CLI_PATH" envfiles "$1" 2>/dev/null
}

# Succeeds when ocfp read the file and masked nothing in it. The quotes of a
# file's own text are escaped in the answer, so only a field can match.
ocfp_holds_no_secret() {
    local answer
    answer="$(printf '{"path":"%s"}\n' "$1" | ocfp_envfiles read)" || return 1
    case "$answer" in
        *'"masked":'* | *'"withheld":'*) return 1 ;;
        '{"ok":{'*) return 0 ;;
    esac
    return 1
}

# Makes the repository of one deployment directory.
ocfp_init_deployment_repo() (
    deployment="$1"
    unset "${!GIT_@}"
    umask 077
    cd -- "${DEPLOYMENTS_ROOT}/${deployment}" || exit 1

    if [ -L .gitignore ] || { [ -e .gitignore ] && [ ! -f .gitignore ]; }; then
        log_warning "${deployment}/.gitignore is not a regular file, so init cannot add what git must ignore"
        echo "` + operatorNoticeMarker + `The .gitignore of the ${deployment} deployment on the bastion isn't a regular file, so init can't add what git must ignore. Replace it with a regular file."
        exit 1
    fi

    # What an earlier run left when it was stopped.
    rm -rf -- .git-ocfp.*

    repo="$(mktemp -d "${PWD}/.git-ocfp.XXXXXX")" || exit 1
    trap 'rm -rf -- "$repo"' EXIT

    repo_git() {
        git --git-dir="$repo" --work-tree="$PWD" -c core.fsmonitor=false -c core.hooksPath=/dev/null \
            -c gc.auto=0 -c maintenance.auto=false -c commit.gpgsign=false \
            -c user.name="$DEPLOYMENT_GIT_NAME" -c user.email="$DEPLOYMENT_GIT_EMAIL" "$@"
    }

    git --git-dir="$repo" init --quiet --template= >/dev/null 2>&1 || exit 1
    git config --file "${repo}/config" core.bare false || exit 1
    repo_git symbolic-ref HEAD refs/heads/main || exit 1
    if [ "$DEPLOYMENT_GIT_KEEP" = yes ]; then
        git config --file "${repo}/config" user.name "$DEPLOYMENT_GIT_NAME" || exit 1
        git config --file "${repo}/config" user.email "$DEPLOYMENT_GIT_EMAIL" || exit 1
    fi

    if ! grep -Fxq -- "${DEPLOYMENT_GITIGNORE%%$'\n'*}" .gitignore 2>/dev/null; then
        if [ -s .gitignore ] && [ -n "$(tail -c 1 .gitignore)" ]; then
            echo >> .gitignore || exit 1
        fi
        printf '%s\n' "$DEPLOYMENT_GITIGNORE" >> .gitignore || exit 1
    fi
    repo_git add -f -- .gitignore || exit 1

    count=0
    for file in *.yml ops/*.yml; do
        if [ ! -f "$file" ] || [ -L "$file" ] || [ ! -r "$file" ]; then
            continue
        fi
        if [ "$file" != "${file#ops/}" ] && { [ -L ops ] || [ -e ops/.git ]; }; then
            continue
        fi
        [[ "${file#ops/}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*\.yml$ ]] || continue
        repo_git check-ignore -q -- "$file" && continue
        if ! ocfp_holds_no_secret "${deployment}/${file}"; then
            log_warning "${deployment}/${file} holds a literal secret or cannot be checked for one, so it is not committed. Move the secret to vault, and then commit the file."
            echo "` + operatorNoticeMarker + `Init didn't commit some env or ops files of the ${deployment} deployment, because they hold a literal secret or couldn't be checked for one. Run 'git status' in that deployment's directory on the bastion to find them, move each secret to vault, and then commit the files."
            continue
        fi
        repo_git add -- "$file" || exit 1
        count=$((count + 1))
    done

    repo_git commit --quiet --no-verify -m "Record the ${deployment} environment files" >/dev/null 2>&1 || exit 1

    # A repository that turned up in the meantime wins over this one.
    if [ -e .git ] || [ -L .git ]; then
        exit 1
    fi
    mv -- "$repo" .git || exit 1
    log_success "Made ${DEPLOYMENTS_ROOT}/${deployment} a git repository, with env and ops files in its first commit: ${count}"
)
`

// deploymentReposLoop runs the functions over the deployments. A directory
// whose name the editor would refuse is passed over.
const deploymentReposLoop = `UNVERSIONED_DEPLOYMENTS=()
for deploy_dir in "${DEPLOYMENTS_ROOT}"/*; do
    if [ -L "$deploy_dir" ] || [ ! -d "${deploy_dir}/.genesis" ] || [ -L "${deploy_dir}/.genesis" ]; then
        continue
    fi
    [[ "${deploy_dir##*/}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || continue
    if ! ocfp_in_a_repo "$deploy_dir"; then
        UNVERSIONED_DEPLOYMENTS+=("${deploy_dir##*/}")
    fi
done

if [ "${#UNVERSIONED_DEPLOYMENTS[@]}" -gt 0 ]; then
    ENVFILES_ANSWER=""
    if [ -n "$OCFP_CLI_PATH" ]; then
        ENVFILES_ANSWER="$(ocfp_envfiles list </dev/null || true)"
    fi
    case "$ENVFILES_ANSWER" in
        '{"ok":'* | '{"code":'*)
            for deployment in "${UNVERSIONED_DEPLOYMENTS[@]}"; do
                if ! ocfp_init_deployment_repo "$deployment"; then
                    log_warning "Could not make ${DEPLOYMENTS_ROOT}/${deployment} a git repository, so its files cannot be saved from the environment file editor. The next ocfp init bastion tries again."
                    echo "` + operatorNoticeMarker + `Init couldn't make the ${deployment} deployment on the bastion a git repository, so the environment file editor can't save files in it. The next init tries again."
                fi
            done
            ;;
        *)
            echo "` + uncheckedReposMarker + `$(ocfp_place)"
            log_warning "These deployment directories are not git repositories: ${UNVERSIONED_DEPLOYMENTS[*]}. The bastion has no ocfp that can check their files for secrets, so init leaves them as they are. Install a newer ocfp with 'ocfp init bastion --ocfp', and then run init again."
            ;;
    esac
fi`
