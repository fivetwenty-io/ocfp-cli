package blocenv

// The codes that the ingress verb refuses with. Each one belongs to one
// step of the verb, so a failed job's code says which step stopped it, and
// none of them ever changes once it ships.
const (
	// CodeIngressConfigMissing is a key the bloc's ingress needs that the
	// bloc config or vault lacks, or holds in a form it cannot use.
	CodeIngressConfigMissing = "INGRESS_CONFIG_MISSING"

	// CodeIngressBusy is a bloc whose ingress another run is reconciling.
	CodeIngressBusy = "INGRESS_BUSY"

	// CodeIngressProviderUnsupported is a bloc whose ingress provider the
	// verb does not reconcile.
	CodeIngressProviderUnsupported = "INGRESS_PROVIDER_UNSUPPORTED"

	// CodeIngressPreflightFailed is any other failure of the preflight.
	CodeIngressPreflightFailed = "INGRESS_PREFLIGHT_FAILED"

	// CodeIngressReconcileFailed is a DNS record that could not be written,
	// or a bastion whose forwarding to HAProxy could not be confirmed.
	CodeIngressReconcileFailed = "INGRESS_RECONCILE_FAILED"

	// CodeIngressVerifyFailed is a record that does not resolve to the
	// bastion, or a CF API that does not answer behind it.
	CodeIngressVerifyFailed = "INGRESS_VERIFY_FAILED"
)

// The codes that the ingress token verbs refuse with. A refusal by either
// names the vault path and key, and never quotes the token.
const (
	// CodeIngressTokenInvalid is an input line that is missing, empty,
	// longer than the verb allows, or holds anything but printable ASCII
	// with no spaces, which every Cloudflare API token is.
	CodeIngressTokenInvalid = "INGRESS_TOKEN_INVALID"

	// CodeIngressTokenShadowed is a bloc config that sets a literal
	// cloudflare.api_token, which wins over any token in vault.
	CodeIngressTokenShadowed = "INGRESS_TOKEN_SHADOWED" //nolint:gosec // a refusal code, which holds no credential

	// CodeIngressTokenWriteFailed is a token that could not be written to
	// the bloc's vault or read back from it, or a vault path that could
	// not be recorded in the bloc config.
	CodeIngressTokenWriteFailed = "INGRESS_TOKEN_WRITE_FAILED" //nolint:gosec // a refusal code, which holds no credential

	// CodeIngressTokenReadFailed is a bloc vault that cannot be reached or
	// read, so the status verb cannot say whether the token is set.
	CodeIngressTokenReadFailed = "INGRESS_TOKEN_READ_FAILED" //nolint:gosec // a refusal code, which holds no credential
)
