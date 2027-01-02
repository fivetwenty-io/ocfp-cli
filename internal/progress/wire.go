// Package progress writes and reads the progress stream that a long-running
// ocfp command produces, one JSON object per line.
package progress

// WireContract is the version of the progress stream format and of the job
// request that asks for it. A reader compares the header's wireContract with
// this value before it trusts the rest of the stream. Contract 2 added the org
// and the bloc to the job request. Contract 3 added the request's action, the
// cancel budget in the header, and the cancel outcome in the result. Contract 4
// added the envfiles.commit verb, whose input line holds up to 128 KiB. The
// request did not change, so a CLI of contract 4 also takes a request of
// contract 3, and a requester asks for 4 when it needs what 4 added. Contract 5
// added OCFP_GENESIS_DEPLOYMENT to genesis.deploy and genesis.diff, which
// an older CLI drops unread, so a requester that names a deployment asks for
// 5. Contract 5 also added the pve.foundation.check verb, and it changed
// nothing else in the request. Contract 6 added OCFP_BLOC_DEFINITION_DIGEST,
// the digest of the bloc definition a job was approved under, which any verb
// takes and an older CLI ignores, so a requester that names it asks for 6.
// Contract 7 made bloc-config.set and bloc-config.set-access change only the
// bytes of the edited values, where an older CLI writes the whole config file
// again, and added the placement, bastion flavor, and deployment mode fields.
// The request did not change, so a requester of either verb asks for 7.
// Contract 8 added OCFP_ADOPT_EXISTING. From 8 on, cf.create refuses a CF
// that the director lists and the host holds no record of, unless the request
// sets that name to true. An older CLI drops the name unread and takes such a
// CF either way, so a requester that adopts one asks for 8.
// Contract 9 added the attach action, which asks for the stream of a job this
// host already has and is refused with JOB_NOT_FOUND when it has none. A run
// request would start such a job a second time, and an older CLI refuses the
// action, so a requester that attaches asks for 9.
// Contract 10 added the genesis.certificates-renew and
// genesis.certificates-issue verbs, and OCFP_CERTIFICATE_PATHS, which names
// the certificates they act on. An older CLI has neither verb, so a
// requester of either one asks for 10.
// Contract 11 made services.mgmt.create and services.ocf.create refuse, with
// SERVICES_STATE_MISSING, a service that the director lists and the host
// never recorded, unless the request holds OCFP_ADOPT_EXISTING. An older CLI
// deploys over it, so a requester of either one asks for 11.
// Contract 12 added the bosh.start, bosh.stop, bosh.restart,
// bosh.recreate-fix, bosh.disk-delete, bosh.disk-attach, bosh.release-delete,
// bosh.stemcell-delete, bosh.cloudcheck-resolve, and genesis.deploy-recreate
// verbs, which an older CLI refuses as unknown. It also made a bosh.recreate
// of one instance leave the rest of its deployment alone, where an older CLI
// brings the whole deployment up to date first, so a requester that counts on
// that asks for 12. Contract 12 also added the pve.start, pve.shutdown,
// pve.reboot, pve.migrate, and pve.backup verbs, which an older CLI refuses as
// unknown too.
const WireContract = 12
