package jobexec

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// The codes of the refusals that BOSH gives an operation, for the ones a
// person can do something about. Each is part of the verbs' contract with
// whoever reads their output, so none of them ever changes once it ships.
const (
	codeBOSHBusy             = "BOSH_BUSY"
	codeBOSHTaskCanceled     = "BOSH_TASK_CANCELED"
	codeBOSHAgentSilent      = "BOSH_AGENT_UNRESPONSIVE"
	codeBOSHInstanceNotFound = "BOSH_INSTANCE_NOT_FOUND"
	codeBOSHInstanceIgnored  = "BOSH_INSTANCE_IGNORED"

	// codeBOSHInstanceNotStopped is an instance that has to be stopped
	// before BOSH attaches a disk to it.
	codeBOSHInstanceNotStopped = "BOSH_INSTANCE_NOT_STOPPED"

	// codeBOSHDiskNotOrphaned is a disk that the director does not list as
	// orphaned.
	codeBOSHDiskNotOrphaned = "BOSH_DISK_NOT_ORPHANED"

	// codeBOSHNoPersistentDisk is an instance whose manifest gives it no
	// persistent disk, so it cannot be given another.
	codeBOSHNoPersistentDisk = "BOSH_INSTANCE_WITHOUT_DISK"

	// codeBOSHNothingResolved is a cloud check whose problems offer none of
	// the resolutions that the request names.
	codeBOSHNothingResolved = "BOSH_NOTHING_RESOLVED"

	// codeBOSHNoFix is a repair of the management director's own VM, which
	// no director manages.
	codeBOSHNoFix = "BOSH_FIX_NEEDS_DIRECTOR"

	// codeBOSHTaskNotRunning is a task to cancel that neither waits nor
	// runs.
	codeBOSHTaskNotRunning = "BOSH_TASK_NOT_RUNNING"

	// codeBOSHTaskBuildsDirector is a task to cancel that works on a
	// director's own deployment, or that may.
	codeBOSHTaskBuildsDirector = "BOSH_TASK_BUILDS_DIRECTOR"

	// codeBOSHNotRead is a list of the director's that could not be read.
	codeBOSHNotRead = "BOSH_NOT_READ"

	codeBOSHReleaseNotFound  = "BOSH_RELEASE_NOT_FOUND"
	codeBOSHReleaseInUse     = "BOSH_RELEASE_IN_USE"
	codeBOSHStemcellNotFound = "BOSH_STEMCELL_NOT_FOUND"
	codeBOSHStemcellInUse    = "BOSH_STEMCELL_IN_USE"
)

// The numbers the director gives its errors, in its errors.rb.
const (
	directorErrorOther            = 100
	directorErrorTaskCanceled     = 10001
	directorErrorReleaseNotFound  = 30005
	directorErrorVersionNotFound  = 30006
	directorErrorReleaseInUse     = 30007
	directorErrorVersionInUse     = 30008
	directorErrorStemcellNotFound = 50003
	directorErrorStemcellInUse    = 50004
	directorErrorInstanceNotFound = 70001
	directorErrorInstanceIgnored  = 140021
	directorErrorOneIgnored       = 190020
	directorErrorRPCTimeout       = 450002
	directorErrorPersistentDisk   = 520000
	directorErrorAttachInstance   = 520001
	directorErrorAttachNoDisk     = 520002
	directorErrorAttachState      = 520003
)

var (
	// boshTaskFailed is the line in which bosh names the task that failed.
	boshTaskFailed = regexp.MustCompile(`Expected task '([0-9]{1,18})' to succeed but state is`)

	// boshTaskEnded is a cancel that the director refused, because the task
	// had ended by then or was being canceled already.
	boshTaskEnded = regexp.MustCompile(`Cannot cancel task [0-9]{1,18}: invalid state`)

	// boshHTTPRefused is a request that the director refused before it
	// made a task.
	boshHTTPRefused = regexp.MustCompile(`non-successful status code '[0-9]{3}' response '(\{.*\})'`)
)

// boshError is an error of the director's.
type boshError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// boshAnswer is what the run of an operation heard bosh say.
type boshAnswer struct {
	// task is the task that failed, and refused the error of a request
	// that made no task.
	task    string
	refused boshError

	// ended is set when a task that was to be canceled had ended.
	ended bool
}

// hear takes one line of genesis's output.
func (a *boshAnswer) hear(line string) {
	if boshTaskEnded.MatchString(line) {
		a.ended = true
	}

	if m := boshTaskFailed.FindStringSubmatch(line); m != nil {
		a.task = m[1]
	}

	if m := boshHTTPRefused.FindStringSubmatch(line); m != nil {
		var e boshError
		if json.Unmarshal([]byte(m[1]), &e) == nil {
			a.refused = e
		}
	}
}

// explain returns the refusal that made the operation fail, or nil when the
// director gave none that has a code here. bosh prints the message of a
// task's error but not its number, so the number comes from the task's
// events. target is the flag that names the director.
func (a *boshAnswer) explain(ctx context.Context, ask genesisAsk, target string) error {
	if a.ended {
		return refuseTaskEnded()
	}

	e := a.refused

	if a.task != "" {
		// bosh exits nonzero here too, because the task failed.
		buf, _, err := ask(ctx, io.Discard, "bosh", target, "task", "--event", a.task)
		if err != nil {
			return err
		}

		e = boshTaskError(buf.String())
	}

	refusal := boshRefusal(e)
	if refusal == nil {
		return nil
	}

	return refusal
}

// explainBOSH makes the run fail with the code of BOSH's refusal when BOSH
// gave one. target is the flag that names the director.
func explainBOSH(run *genesisRun, target string) {
	answer := &boshAnswer{}
	run.heard = answer.hear
	run.explain = func(ctx context.Context, code int, ask genesisAsk) error {
		if code == 0 {
			return nil
		}

		return answer.explain(ctx, ask, target)
	}
}

// boshTaskError is the last error among a task's events, one JSON object to
// a line.
func boshTaskError(events string) boshError {
	var last boshError

	for line := range strings.Lines(events) {
		var event struct {
			Error *boshError `json:"error"`
		}

		if json.Unmarshal([]byte(strings.TrimSpace(line)), &event) == nil && event.Error != nil {
			last = *event.Error
		}
	}

	return last
}

// boshRefusal is the refusal for an error of the director's, or nil for one
// that has no code here. It never repeats the director's own text, which
// the job's log holds.
func boshRefusal(e boshError) *mgmtenv.Refusal {
	switch e.Code {
	case directorErrorOther:
		if strings.HasPrefix(e.Message, "Failed to acquire lock") {
			return mgmtenv.Refuse(codeBOSHBusy, "another BOSH task holds what this operation needs; wait for that task to end, and try again")
		}
	case directorErrorTaskCanceled:
		return mgmtenv.Refuse(codeBOSHTaskCanceled, "someone canceled the operation's BOSH task, so it may have stopped part way; look at the instances before you try again")
	case directorErrorReleaseNotFound, directorErrorVersionNotFound:
		return refuseNoRelease()
	case directorErrorReleaseInUse, directorErrorVersionInUse:
		return mgmtenv.Refuse(codeBOSHReleaseInUse, "a deployment still uses this release, so BOSH kept it; deploy that deployment with another version, and try again")
	case directorErrorStemcellNotFound:
		return refuseNoStemcell()
	case directorErrorStemcellInUse:
		return mgmtenv.Refuse(codeBOSHStemcellInUse, "a deployment still uses this stemcell, so BOSH kept it; deploy that deployment with another stemcell, and try again")
	case directorErrorInstanceNotFound, directorErrorAttachInstance:
		return mgmtenv.Refuse(codeBOSHInstanceNotFound, "the deployment has no such instance; read its instances again, and choose one of them")
	case directorErrorInstanceIgnored, directorErrorOneIgnored:
		return refuseIgnored()
	case directorErrorAttachNoDisk:
		return mgmtenv.Refuse(codeBOSHNoPersistentDisk, "the deployment's manifest gives this instance no persistent disk; choose an instance that has one, or add one to the manifest and deploy")
	case directorErrorAttachState:
		if strings.Contains(e.Message, "'ignore' state") {
			return refuseIgnored()
		}

		return mgmtenv.Refuse(codeBOSHInstanceNotStopped, "the instance still runs, and BOSH attaches a disk only to a stopped one; stop the instance, and try again")
	case directorErrorPersistentDisk:
		return mgmtenv.Refuse(codeBOSHDiskNotOrphaned, "an instance still uses this disk, so BOSH kept it")
	case directorErrorRPCTimeout:
		return mgmtenv.Refuse(codeBOSHAgentSilent, "the agent of an instance did not answer; recreate that instance with the repair, or run a cloud check")
	}

	return nil
}

func refuseIgnored() *mgmtenv.Refusal {
	return mgmtenv.Refuse(codeBOSHInstanceIgnored, "BOSH is set to ignore an instance that this operation would change; unignore it, and try again")
}
