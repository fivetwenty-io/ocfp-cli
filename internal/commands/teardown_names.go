package commands

import "strings"

// A key pair and a bucket carry no tag, so teardown knows them by their names
// alone, and takes only a name that ocfp gives the bloc, whole. A name that
// holds or starts with the bloc's name can be another bloc's.

// blocKeyPairName is the name of the one key pair bootstrap makes for bloc.
func blocKeyPairName(bloc string) string {
	return bloc + "-keypair"
}

// isBlocBucket reports whether name is a bucket ocfp makes for bloc, or writes
// into its vault for a director or a deployment to use. configured holds the
// bucket names in the bloc's configuration. One of those counts only when it
// holds the bloc's name, so that a shared bucket stays.
func isBlocBucket(name, bloc string, configured []string) bool {
	if bloc == "" {
		return false
	}

	for _, each := range configured {
		if name == each {
			return strings.Contains(name, bloc)
		}
	}

	rest, ok := strings.CutPrefix(name, bloc+"-")
	if !ok {
		return false
	}

	switch rest {
	case "bosh", "shield-backups":
		return true
	}

	env, kind, ok := strings.Cut(rest, "-")
	if !ok || (env != "mgmt" && env != "ocf") {
		return false
	}

	switch kind {
	case "bosh", "artifacts", "shield", "cf", "cf-droplets", "cf-packages", "cf-buildpacks", "cf-resource-pool":
		return true
	}

	return false
}
