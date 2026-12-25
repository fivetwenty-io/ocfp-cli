package jobexec

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// approvedSections are the sections of the definition the tests approve, and
// approvedDigest their digest, which a requester computes by itself. The
// digest is written out so that a change of its form fails here.
var approvedSections = []BlocSection{
	{ID: "provider", Revision: "0123456789abcdef"},
	{ID: "network", Revision: "fedcba9876543210"},
}

const approvedDigest = "sha256:4218d59c40f6c0faaff1c61c90ed6712585fbaaffb189ae23b3f9e65bfa8c6dc"

func TestDefinitionDigestIsTheRequestersForm(t *testing.T) {
	t.Parallel()

	if got := DefinitionDigest(BlocDefinition{Sections: approvedSections}); got != approvedDigest {
		t.Fatalf("digest = %s, want %s", got, approvedDigest)
	}

	swapped := []BlocSection{approvedSections[1], approvedSections[0]}
	if got := DefinitionDigest(BlocDefinition{Sections: swapped}); got != approvedDigest {
		t.Fatalf("digest of the sections in another order = %s, want %s", got, approvedDigest)
	}
}

// TestRunHoldsAJobToItsApprovedDefinition runs jobs that name the definition
// they were approved under against the definition the host holds now.
func TestRunHoldsAJobToItsApprovedDefinition(t *testing.T) {
	t.Parallel()

	edited := []BlocSection{approvedSections[0], {ID: "network", Revision: "0000000000000000"}}

	for _, tc := range []struct {
		name     string
		approved string
		sections []BlocSection
		err      error
		message  string
	}{
		{"the approved definition", approvedDigest, approvedSections, nil, ""},
		{"an edited section", approvedDigest, edited, nil, "changed after the job was approved"},
		{"a section taken away", approvedDigest, approvedSections[:1], nil, "changed after the job was approved"},
		{"an empty digest", "", approvedSections, nil, "changed after the job was approved"},
		{"a definition the loader refuses", approvedDigest, nil, nil, "cannot be read"},
		{"a definition that cannot be read", approvedDigest, nil, errors.New("line 3: token: s3cret-fixture"), "cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := goodRequest()
			req.Env = map[string]string{envApprovedDefinition: tc.approved}
			root := spoolRoot(t)
			rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, req))
			rc.opts.definition = func(bloc string) (BlocDefinition, error) {
				if bloc != req.Bloc {
					t.Errorf("read the definition of bloc %q, want %q", bloc, req.Bloc)
				}

				return BlocDefinition{Sections: tc.sections}, tc.err
			}

			err := rc.run(t)
			if tc.message == "" {
				if err != nil {
					t.Fatalf("Run = %v", err)
				}

				return
			}

			r := wantRefusal(t, err, progress.CodeBlocDefinitionChanged)
			if !strings.Contains(r.Message, tc.message) || strings.Contains(r.Message, "s3cret-fixture") {
				t.Fatalf("message = %q, want one that says %q and quotes no file", r.Message, tc.message)
			}

			wantRefusalStream(t, rc.stdout.Bytes(), progress.CodeBlocDefinitionChanged, req.JobID)
			wantNoPath(t, filepath.Join(root, req.JobID))

			if n := rc.host.calls.Load(); n != 0 {
				t.Fatalf("a refused job ran its verb, which asked for the host name %d times", n)
			}
		})
	}
}

// TestRunReadsNoDefinitionForOtherJobs runs a job that names no definition.
func TestRunReadsNoDefinitionForOtherJobs(t *testing.T) {
	t.Parallel()

	rc := newRun(t, storeWith(t, liveRecord()), spoolRoot(t), signedRequest(t, goodRequest()))
	rc.opts.definition = func(string) (BlocDefinition, error) {
		t.Error("the definition was read for a job that names none")

		return BlocDefinition{}, nil
	}

	if err := rc.run(t); err != nil {
		t.Fatalf("Run = %v", err)
	}
}
