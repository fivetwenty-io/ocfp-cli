package workerunit

import (
	"path/filepath"
)

// The paths of the enrollment on a bastion. Root owns everything under
// EtcDir and TrustDir. The enrollment service owns StateDir, its only
// writable path, so the root steps treat everything in it as hostile.
const (
	// EtcDir holds the root-owned inputs of the enrollment.
	EtcDir = "/etc/bloc-worker"

	// EnrollmentPath is the enrollment address, root-owned at mode 0644.
	EnrollmentPath = EtcDir + "/enrollment"

	// BlocPath is the name of the bloc the bastion serves, which the
	// bootstrap writes as root beside the enrollment address.
	BlocPath = EtcDir + "/bloc"

	// PendingDir is root-only. Prepare keeps the worker key's seed, the
	// install key's seed, and the signed request there, and the install
	// job keeps its progress there. The job deletes it when it finishes.
	PendingDir = EtcDir + "/pending"

	// InstallStatusPath is the install job's last outcome, which the
	// service reads and reports.
	InstallStatusPath = EtcDir + "/install-status.json"

	// AwaitRootDir is root-only. Await keeps the hosting route's URL and
	// the deployment's CA there, which configure trusts over the
	// service's copies.
	AwaitRootDir = EtcDir + "/await"

	// StateDir is the enrollment service's state directory.
	StateDir = "/var/lib/bloc-enroll"

	// StagingDir is where the service places a verified download.
	StagingDir = StateDir + "/staging"

	// AwaitDir is where await hands the service the hosting route, and
	// where the service leaves the address it got.
	AwaitDir = StateDir + "/await"

	// HostPublicKeyPath is the bastion's Ed25519 host public key, which
	// the attestation names.
	HostPublicKeyPath = "/etc/ssh/ssh_host_ed25519_key.pub"

	// HostPrivateKeyPath is the host key's private half, which only
	// prepare signs with, through ssh-keygen.
	HostPrivateKeyPath = "/etc/ssh/ssh_host_ed25519_key"

	// ServiceUser is the system user the enrollment service runs as. It
	// has no shell and no sudo rights.
	ServiceUser = "bloc-enroll"
)

// The files of the enrollment's directories.
const (
	workerSeedFile  = "worker.nk"
	installSeedFile = "install.nk"
	inputsFile      = "inputs.json"
	progressFile    = "progress.json"
	statusFile      = "status.json"
	readyFile       = "ready"
	caFile          = "ca.pem"
	awaitURLFile    = "url"
	awaitTokenFile  = "token"
	awaitAddrFile   = "address"
	handoverDir     = "handover"
	enrollmentFile  = "enrollment"
	stagedBinary    = "bloc-worker"
)

// Layout maps the bastion's absolute paths beneath Root, which is empty
// on a bastion and a temporary directory in a test.
type Layout struct {
	Root string
}

// P returns where abs lies beneath the layout's root.
func (l Layout) P(abs string) string {
	if l.Root == "" {
		return abs
	}

	return filepath.Join(l.Root, abs)
}
