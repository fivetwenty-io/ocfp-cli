package provision

// secretsProviderCheckSnippet stops the phase, before it changes any
// repository, when a repository's secrets provider names a vault that is not
// one of the bloc's own, or when its .genesis/config cannot be read. Someone
// chose that provider, or ocfp cannot tell what it is, so ocfp neither
// replaces nor removes it. With no bloc named there are no own vaults to
// compare with, so nothing is checked.
//
// It defines ocfp_repo_provider, which the clear reads too. graft, or spruce
// where a bloc leaves graft out, turns the config into JSON without
// evaluating it.
func secretsProviderCheckSnippet() []string {
	return []string{
		"    # Prints the safe target that a .genesis/config's secrets provider names,",
		"    # as 'target <name>', or 'none' when there is no provider, or 'unnamed'",
		"    # when the provider names no target. It fails when the file cannot be read.",
		"    ocfp_repo_provider() {",
		"        local tool json",
		"        [ -f \"$1\" ] || return 1",
		"        for tool in graft spruce; do",
		"            if command -v \"$tool\" >/dev/null 2>&1; then",
		"                json=\"$(\"$tool\" json \"$1\" 2>/dev/null)\" || return 1",
		`                jq -rs 'if length == 0 then "none" elif length > 1 then error("more than one document") else (.[0].secrets_provider as $p | if $p == null or $p == {} then "none" elif ($p | type) == "object" and ($p.alias | type) == "string" and $p.alias != "" then "target " + $p.alias else "unnamed" end) end' <<< "$json" 2>/dev/null`,
		"                return",
		"            fi",
		"        done",
		"        return 1",
		"    }",
		"    PROVIDER_REFUSED=no",
		"    for deployment_dir in \"$DEPLOYMENTS_ROOT\"/*; do",
		"        # With no bloc named there is no own vault to compare with.",
		"        if [ -z \"$BLOC_VAULT_TARGET\" ] || [ ! -d \"$deployment_dir\" ]; then",
		"            continue",
		"        fi",
		"        provider_repo=\"$(basename \"$deployment_dir\")\"",
		"        provider_config=\"$deployment_dir/.genesis/config\"",
		"        # A directory that cannot be searched hides its config, so it does not",
		"        # count as a repository without one.",
		"        if [ -x \"$deployment_dir\" ] && { [ ! -d \"$deployment_dir/.genesis\" ] || [ -x \"$deployment_dir/.genesis\" ]; } &&",
		"            [ ! -e \"$provider_config\" ] && [ ! -L \"$provider_config\" ]; then",
		"            continue",
		"        fi",
		"        if ! provider_found=\"$(ocfp_repo_provider \"$provider_config\")\"; then",
		"            log_error \"The $provider_repo repository's .genesis/config cannot be read, so ocfp cannot tell which vault it uses\"",
		"            PROVIDER_REFUSED=yes",
		"            continue",
		"        fi",
		"        case \"$provider_found\" in",
		"            none|\"target $BLOC_VAULT_TARGET\"|\"target $BLOC_INCEPTION_TARGET\") ;;",
		"            \"target \"*)",
		"                log_error \"The $provider_repo repository's secrets provider names the safe target ${provider_found#target }, which is not one of the vaults of bloc ${OCFP_BLOC}\"",
		"                PROVIDER_REFUSED=yes",
		"                ;;",
		"            *)",
		"                log_error \"The $provider_repo repository's secrets provider names no safe target, so ocfp cannot tell which vault it uses\"",
		"                PROVIDER_REFUSED=yes",
		"                ;;",
		"        esac",
		"    done",
		"    if [ \"$PROVIDER_REFUSED\" = yes ]; then",
		"        log_error \"ocfp leaves a secrets provider like that as it is, so no deployment was changed; correct each repository named above and run this again\"",
		"        exit 1",
		"    fi",
		"    ",
	}
}

// secretsProviderKeepSnippet leaves a repository alone when its secrets
// provider names the bloc's own vault, as it does once the vault migration
// has pointed it there. Taking it out would leave Genesis on whichever safe
// target is current, and that one belongs to the operator.
func secretsProviderKeepSnippet() []string {
	return []string{
		"            if [ -n \"$BLOC_VAULT_TARGET\" ] && [ \"$(ocfp_repo_provider \"$GENESIS_CONFIG\" || true)\" = \"target $BLOC_VAULT_TARGET\" ]; then",
		"                log_info \"  Secrets provider already names the bloc vault $BLOC_VAULT_TARGET: $deployment_name\"",
		"                KEPT_COUNT=$((KEPT_COUNT + 1))",
		"                continue",
		"            fi",
		"            ",
	}
}
