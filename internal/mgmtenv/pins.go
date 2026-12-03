package mgmtenv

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
