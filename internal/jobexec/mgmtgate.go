package jobexec

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// mgmtStepGate checks the new director before the verb calls it built.
const mgmtStepGate = "gate"

// mgmtDirector is what `bosh env --json` says of a director.
type mgmtDirector struct {
	name, uuid, version string
}

// gate checks that the director answers with a UUID, lists the env's
// stemcell, and that `genesis <env> info` succeeds, without any of its
// output, which holds the director's credentials. It records the
// director's name, UUID, and version as step_progress events, whose
// messages read director_name=<name>, director_uuid=<uuid>, and
// director_version=<version>. Once the gate passes, it writes the marker
// that keeps a later run from building the director again.
func (x *mgmtRun) gate(ctx context.Context) (string, int, error) {
	director, err := x.directorEnv(ctx)
	if err != nil {
		return "", 0, err
	}

	for _, kv := range [][2]string{
		{"director_name", director.name},
		{"director_uuid", director.uuid},
		{"director_version", director.version},
	} {
		err = x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: mgmtStepGate, Message: kv[0] + "=" + kv[1]})
		if err != nil {
			return "", 0, err
		}
	}

	err = x.gateStemcell(ctx)
	if err != nil {
		return "", 0, err
	}

	// The kit's info hook prints the director's credentials, so none of
	// its output reaches the job, and a failure gives its FATAL lines.
	fatal := &fatalLines{}

	code, err := x.runGenesisTo(ctx, mgmtStepGate, io.Discard, fatal, "info")
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(mgmtenv.CodeGateFailed, "genesis info for the env exited %d%s", code, infoFailure(fatal))
	}

	err = os.WriteFile(x.paths.gatePassed(), nil, 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the gate marker of %s: %w", x.paths.env, err))
	}

	return "the director answers, lists the env's stemcell, and genesis info succeeds", 0, nil
}

// directorEnv reads the director's name, UUID, and version through
// `genesis <env> bosh env --json`, and refuses a director that gives no
// UUID.
func (x *mgmtRun) directorEnv(ctx context.Context) (mgmtDirector, error) {
	var buf boundedBuffer

	code, err := x.runGenesis(ctx, mgmtStepGate, &buf, "bosh", "env", "--json")
	if err != nil {
		return mgmtDirector{}, err
	}

	if code != 0 {
		return mgmtDirector{}, mgmtenv.Refuse(mgmtenv.CodeGateFailed, "genesis bosh env for the env exited %d", code)
	}

	rows, err := boshRows(buf.Bytes())
	if err != nil || buf.over || len(rows) == 0 {
		return mgmtDirector{}, mgmtenv.Refuse(mgmtenv.CodeGateFailed, "genesis bosh env for the env gave no director that the step reads")
	}

	d := mgmtDirector{name: rowString(rows[0], "name"), uuid: rowString(rows[0], "uuid"), version: rowString(rows[0], "version")}
	if d.uuid == "" {
		return mgmtDirector{}, mgmtenv.Refuse(mgmtenv.CodeGateFailed, "the director gave no uuid")
	}

	return d, nil
}

// gateStemcell refuses unless the director lists the stemcell that the
// stemcell step recorded for the pinned sha1.
func (x *mgmtRun) gateStemcell(ctx context.Context) error {
	known, err := readStemcellRecord(x.paths.stemcellRecord(x.rendered.StemcellSHA1))
	if err != nil {
		return stepFailed(err)
	}

	if known == nil {
		return mgmtenv.Refuse(mgmtenv.CodeGateFailed, "the stemcell step recorded no name and version for the pinned stemcell")
	}

	var buf boundedBuffer

	code, err := x.runGenesis(ctx, mgmtStepGate, &buf, "bosh", "stemcells", "--json")
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(mgmtenv.CodeGateFailed, "genesis bosh stemcells for the env exited %d", code)
	}

	listed, err := parseBoshStemcells(buf.Bytes())
	if err != nil || buf.over {
		return mgmtenv.Refuse(mgmtenv.CodeGateFailed, "the director's stemcell list is not one the step reads")
	}

	if !slices.Contains(listed, *known) {
		return mgmtenv.Refuse(mgmtenv.CodeGateFailed, "the director does not list stemcell %s", known.String())
	}

	return nil
}
