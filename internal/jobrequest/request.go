// Package jobrequest is the format of a signed job request, which a requester
// writes and a bastion reads. It imports only the standard library, so that a
// program which only handles requests takes on none of what running a job
// takes. Package jobexec checks requests and runs the jobs they ask for.
package jobrequest

import "time"

// RequestFormatV1 is the only signed job request format that job exec reads.
const RequestFormatV1 = 1

// RequestSigningContext is prefixed to a job request's payload before it is
// signed. It differs from the owner record's signing context, so that a signed
// owner record can never pass as a signed job request, nor the other way round.
const RequestSigningContext = "ocfp-job-request-v1\n"

// The actions a job request can ask for.
const (
	// ActionRun runs the job named by the request's verb.
	ActionRun = "run"

	// ActionCancel asks a running job to stop.
	ActionCancel = "cancel"

	// ActionAttach asks for the stream of a job that this host already
	// has, and never starts one. Contract 9 added it.
	ActionAttach = "attach"

	// ActionWireContract asks which wire contract this host reads. Only job
	// contract answers it, and job exec refuses it.
	ActionWireContract = "wire-contract"
)

// Request is the payload of a job request.
type Request struct {
	// WireContract is the version of the progress stream the requester reads.
	WireContract int `json:"wireContract"`

	// Action is ActionRun, ActionCancel, ActionAttach, or
	// ActionWireContract. It sits inside the signed payload, so a signed
	// request can never be replayed as one of another action. A cancel, an
	// attach, and a wire contract query name no verb, env, or interactive.
	Action string `json:"action"`

	// JobID names the job and its spool directory.
	JobID string `json:"jobId"`

	// Verb names what the job does. A cancel, an attach, and a wire
	// contract query leave it empty.
	Verb string `json:"verb"`

	// InstallationID, InstanceID, and Epoch name the requester. They must
	// match the owner record.
	InstallationID string `json:"installationId"`
	InstanceID     string `json:"instanceId"`
	Epoch          uint64 `json:"epoch"`

	// Org and Bloc name the organization and the bloc the job is for. They
	// must match the owner record, which names the org and the bloc this
	// host serves.
	Org  string `json:"org"`
	Bloc string `json:"bloc"`

	// Env holds environment variables for the job.
	Env map[string]string `json:"env,omitempty"`

	// Interactive says whether the job reads answers on its standard input.
	Interactive bool `json:"interactive,omitempty"`

	// IssuedAt is when the requester signed the request.
	IssuedAt time.Time `json:"issuedAt"`
}

// SignedRequest is the signed form of a job request as it is sent. The payload
// is the request's JSON exactly as it was signed, kept as bytes so that the
// bastion verifies what the requester signed and never a re-encoding of it.
type SignedRequest struct {
	Format    int    `json:"format"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

// RequestSigningBytes returns the message that is signed for payload, which is
// RequestSigningContext followed by payload. The result never shares memory
// with payload.
func RequestSigningBytes(payload []byte) []byte {
	msg := make([]byte, 0, len(RequestSigningContext)+len(payload))
	msg = append(msg, RequestSigningContext...)

	return append(msg, payload...)
}
