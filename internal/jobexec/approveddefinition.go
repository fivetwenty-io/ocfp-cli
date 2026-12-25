package jobexec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// envApprovedDefinition holds the digest of the bloc definition that a
// person approved the job under, as DefinitionDigest gives it. A request
// that names it runs only while the definition on this host still has that
// digest. The wrapper reads it, and the verb never sees it.
const envApprovedDefinition = "OCFP_BLOC_DEFINITION_DIGEST"

// DefinitionDigest is one digest of d, taken over the revision of each of
// its sections. It is "sha256:" and the hex digest of the lines id=revision,
// sorted and joined with newlines. It changes with any section, and it is
// the same for any order of them.
func DefinitionDigest(d BlocDefinition) string {
	lines := make([]string, 0, len(d.Sections))
	for _, s := range d.Sections {
		lines = append(lines, s.ID+"="+s.Revision)
	}

	slices.Sort(lines)

	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))

	return "sha256:" + hex.EncodeToString(sum[:])
}

// checkApprovedDefinition refuses a request with BLOC_DEFINITION_CHANGED
// when it names the definition it was approved under and read gives another
// one for the bloc now. A definition that cannot be read is refused as well,
// because nothing then says that it is the approved one. The message never
// repeats the reader's error, which may quote the config file.
func checkApprovedDefinition(req Request, read func(bloc string) (BlocDefinition, error)) error {
	approved, named := req.Env[envApprovedDefinition]
	if !named {
		return nil
	}

	d, err := read(req.Bloc)
	if err != nil || len(d.Sections) == 0 {
		return refuse(progress.CodeBlocDefinitionChanged,
			fmt.Sprintf("the definition of bloc %s cannot be read on this host, so the job did not start", quote(req.Bloc)))
	}

	if DefinitionDigest(d) != approved {
		return refuse(progress.CodeBlocDefinitionChanged,
			fmt.Sprintf("the definition of bloc %s changed after the job was approved, so the job did not start", quote(req.Bloc)))
	}

	return nil
}

// hostDefinition reads bloc's definition from the host's own config file.
func hostDefinition(bloc string) (BlocDefinition, error) { return ReadBlocDefinition("", bloc) }
