package blocenv

// The codes that the fqdns.populate verb refuses with. Each one belongs to
// one step of the verb, so a failed job's code says which step stopped it,
// and none of them ever changes once it ships.
const (
	// CodeFQDNsBaseInvalid is a request whose base is missing or is not
	// lowercase DNS labels joined by dots. The job reads nothing and writes
	// nothing.
	CodeFQDNsBaseInvalid = "FQDNS_BASE_INVALID"

	// CodeFQDNsConfigMissing is a bloc that this host's enrollment does not
	// name, or whose config cannot be loaded.
	CodeFQDNsConfigMissing = "FQDNS_CONFIG_MISSING"

	// CodeFQDNsBusy is a bloc whose fqdns another run is populating.
	CodeFQDNsBusy = "FQDNS_BUSY"

	// CodeFQDNsBaseConflict is a vault that already holds the bloc's fqdns
	// under a base other than the one asked for. The message names both
	// bases, and the job changes nothing.
	CodeFQDNsBaseConflict = "FQDNS_BASE_CONFLICT"

	// CodeFQDNsPopulateFailed is any other failure to record the base or
	// to write the fqdns, such as a vault that cannot be reached.
	CodeFQDNsPopulateFailed = "FQDNS_POPULATE_FAILED"
)
