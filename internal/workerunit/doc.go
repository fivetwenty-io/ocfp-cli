// Package workerunit enrolls and installs a bloc's worker on its bastion.
// It holds the enrollment's root steps and its unprivileged service: the
// preparing and signing of the enrollment request with the bastion's SSH
// host key, the service that sends it and fetches and verifies the worker
// once a person approves it, and the install job that installs the worker
// and hands it its key. It also renders what bastion init runs over SSH to
// set the enrollment up: the worker's systemd unit, its directory, its
// bastion record, its loopback SSH key, and the placing of the enrollment
// address. Both take the worker's names and paths from here.
package workerunit
