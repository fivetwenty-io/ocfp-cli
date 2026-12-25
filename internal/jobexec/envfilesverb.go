package jobexec

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// verbEnvFilesCommit saves one environment file and commits it. The new
// content is the verb's input line, gzip compressed and then base64 encoded,
// so it never sits in the signed request, its env, or argv. The verb's env
// names the file, the hash the read gave, the commit subject, and the id of
// the person who asked.
const verbEnvFilesCommit = "envfiles.commit"

// envInputMax bounds the input line of the save, which is the one verb that
// takes a line longer than maxVerbInput.
const envInputMax = 128 << 10

// envCommitBudget is how long the save has to stop once a cancel arrives.
// The commit runs the repository's hooks, which envCommitTimeout bounds.
const envCommitBudget = envCommitTimeout + 30*time.Second

// The env keys of the save.
const (
	envFilePathKey    = "ENVFILE_PATH"
	envFileBaseKey    = "ENVFILE_BASE"
	envFileSubjectKey = "ENVFILE_SUBJECT"
	envFileAuthorKey  = "ENVFILE_AUTHOR"
)

const (
	envStepCommit = "commit"

	codeEnvContentInvalid = "ENVFILE_CONTENT_INVALID"
	codeEnvSaveFailed     = "ENVFILE_SAVE_FAILED"
)

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{
	name:         verbEnvFilesCommit,
	cancelBudget: envCommitBudget,
	run:          runEnvFilesCommit,
	input:        verbInput{max: envInputMax, code: codeEnvContentInvalid},
})

// envRefusals says what each refused save means. None quotes the file.
var envRefusals = map[string]string{
	"ENVFILE_PATH_INVALID":    "the path is not an environment file or an ops file of a deployment",
	"ENVFILE_NOT_FOUND":       "there is no such file",
	"ENVFILE_LINKED":          "the file is a symlink or lies under one",
	"ENVFILE_TOO_LARGE":       "the file is larger than 256 KiB",
	"ENVFILE_SUBJECT_INVALID": "the commit subject is empty, longer than 48 characters, or assigns a secret",
	"ENVFILE_AUTHOR_INVALID":  "the request names no valid author",
	"ENVFILE_CHANGED":         "the file changed since it was opened; open it again and repeat the edit",
	"ENVFILE_UNCOMMITTED":     "the file holds changes that are not committed; commit or discard them on this host first",
	"ENVFILE_WITHHELD":        "the file cannot be shown with its secrets masked, so it cannot be edited here",
	"ENVFILE_UNPARSEABLE":     "the new content is not valid YAML",
	"ENVFILE_SECRET_LITERAL":  "the new content adds a literal secret; keep it in vault and refer to it with (( vault ))",
	"ENVFILE_MASK_UNMATCHED":  "a masked value was moved, copied, or renamed, so its value cannot be put back",
	"ENVFILE_UNCHANGED":       "the new content is the same as the file",
	"ENVFILE_COMMIT_FAILED":   "git refused the commit, so the file was put back; check the repository's hooks and state",
}

// runEnvFilesCommit saves the environment file the job names, on the host it
// runs on.
func runEnvFilesCommit(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return commitEnvFile(ctx, j, HostEnvFiles(), hostEnvLocks(), os.Getenv)
}

// commitEnvFile runs the save's one step against e. It holds the lock of
// each environment that the file reaches, so no deploy reads a file that is
// being saved, and no save changes one that a deploy is reading.
func commitEnvFile(ctx context.Context, j Job, e EnvFiles, locks envLocks, getenv func(string) string) (int, error) {
	x := newBlocRun(blocDeploy{}, blocKind{verb: verbEnvFilesCommit}, j)

	return x.runSteps(ctx, []blocStep{{envStepCommit, func(ctx context.Context) (string, int, error) {
		content, err := envContent(jobInput(j))
		if err != nil {
			return "", 0, mgmtenv.Refuse(codeEnvContentInvalid, "the content did not arrive whole, so nothing was written")
		}
		defer clear(content)

		release, err := locks.claimFile(ctx, e.Root, getenv(envFilePathKey))
		if err != nil {
			return "", 0, err
		}
		defer release()

		done, err := e.Commit(ctx, EnvFileCommitRequest{
			Path:    getenv(envFilePathKey),
			Base:    getenv(envFileBaseKey),
			Subject: getenv(envFileSubjectKey),
			Author:  getenv(envFileAuthorKey),
			Content: content,
		})
		if err != nil {
			return "", 0, envRefusal(err)
		}

		msg := fmt.Sprintf("committed %s as %s; the commit stays on this host and is not pushed", done.Path, done.Commit)

		return msg, 0, j.Log("stdout", msg)
	}}})
}

// envRefusal is the refusal the job reports for a failed save.
func envRefusal(err error) error {
	code := EnvFileCode(err)
	if reason, ok := envRefusals[code]; ok {
		return mgmtenv.Refuse(code, "%s", reason)
	}

	return mgmtenv.Refuse(codeEnvSaveFailed, "the file could not be saved: %s", quote(err.Error()))
}

// envContent decodes the input line of a save. A line that was cut short
// fails the gzip check, so a part of a file is never written.
func envContent(line []byte) ([]byte, error) {
	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(line)))
	if err != nil {
		return nil, fmt.Errorf("open the content: %w", err)
	}

	content, err := io.ReadAll(io.LimitReader(zr, EnvFileMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the content: %w", err)
	}

	return content, nil
}
