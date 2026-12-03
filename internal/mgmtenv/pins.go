package mgmtenv

import "strings"

// Pins are what the mgmt env file pins on a Proxmox VE bloc that the bosh
// kit's develop branch does not already default. The kit defaults the
// Proxmox CPI release, and its source-releases feature brings bpm 1.4.41,
// so the stemcell is all that is left. The bloc config can override it.
type Pins struct {
	// StemcellURL and StemcellSHA1 name the stemcell that create-env boots
	// the director from, and that the director is given once it is up.
	StemcellURL  string
	StemcellSHA1 string
}

// PVEPins returns the pins for a Proxmox VE bloc: the noble stemcell 1.647
// for OpenStack KVM, which the Proxmox CPI boots.
func PVEPins() Pins {
	return Pins{
		StemcellURL:  "https://storage.googleapis.com/bosh-core-stemcells/1.647/bosh-stemcell-1.647-openstack-kvm-ubuntu-noble.tgz",
		StemcellSHA1: "4d4b3a00bf3db69332bb5f310949edd8c9a58061",
	}
}

// PinnedStemcell returns the stemcell that the mgmt env pins: the URL and
// SHA-1 that overrides, the bloc config's deployments.bosh.mgmt map, sets
// when it sets both, and pins otherwise. Every director of the bloc runs
// this one stemcell. A pair that is half set, a URL that is not https or
// that carries credentials, and a SHA-1 that is not 40 lowercase hex
// digits are refused with code, which is the code of the env that asks.
func PinnedStemcell(overrides map[string]any, pins Pins, code string) (Pins, error) {
	var got [2]string

	for i, k := range []string{"stemcell_url", "stemcell_sha1"} {
		v, ok := overrides[k]
		if !ok || v == nil {
			continue
		}

		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
			return Pins{}, Refuse(code, "%s.%s in the bloc config is not a one-line string", OverridesKey, k)
		}

		got[i] = strings.TrimSpace(s)
	}

	url, sum := got[0], got[1]

	switch {
	case url == "" && sum == "":
		url, sum = pins.StemcellURL, pins.StemcellSHA1
	case url == "" || sum == "":
		return Pins{}, Refuse(code, "%s.stemcell_url and %s.stemcell_sha1 in the bloc config must be set together", OverridesKey, OverridesKey)
	}

	if !strings.HasPrefix(url, "https://") || strings.ContainsAny(url, "@ \t\r\n") {
		return Pins{}, Refuse(code, "the stemcell URL is not an https URL without credentials")
	}

	if !sha1Hex.MatchString(sum) {
		return Pins{}, Refuse(code, "the stemcell SHA-1 is not 40 lowercase hex digits")
	}

	return Pins{StemcellURL: url, StemcellSHA1: sum}, nil
}

// Features are the kit features of the mgmt env. internal-db keeps the
// director's database on the director, and source-releases builds the
// releases against the pinned stemcell, which the kit's compiled releases
// do not match. internal-blobstore keeps the director's own blobstore: a
// Proxmox VE bloc has no cloud blobstore, and the kit defines the
// blobstore's secrets and variables for an ocfp env only when the env
// names it.
func Features() []string {
	return []string{"ocfp", "internal-db", "source-releases", "internal-blobstore"}
}
