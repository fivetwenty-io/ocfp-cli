package jobexec

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// envRev is the only form of a commit that a read takes.
var envRev = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// envGitTimeout bounds one git command.
const envGitTimeout = 3 * time.Second

// EnvFileCommit is one commit of a file's history.
type EnvFileCommit struct {
	SHA     string    `json:"sha"`
	Time    time.Time `json:"time"`
	Author  string    `json:"author"`
	Subject string    `json:"subject"`
}

// EnvFileLog is the history of one file, newest first. Tracked is false for
// a file that no repository holds.
type EnvFileLog struct {
	Path    string          `json:"path"`
	Tracked bool            `json:"tracked"`
	Commits []EnvFileCommit `json:"commits"`
	Cut     bool            `json:"cut,omitempty"`
}

// envGit runs git in dir, which lies under root. It looks for no repository
// above root, takes no optional lock, and runs no hook, pager, or fsmonitor
// that the repository's own configuration names.
func envGit(ctx context.Context, root, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, envGitTimeout)
	defer cancel()

	full := append([]string{
		"-C", dir, "--no-pager", "--no-optional-locks",
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false",
	}, args...)

	cmd := exec.CommandContext(ctx, "git", full...) //nolint:gosec // fixed flags, a checked revision, and a checked name after "--"

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	cmd.Env = append(cmd.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(root), "GIT_NO_REPLACE_OBJECTS=1")

	var out bytes.Buffer

	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}

	return out.Bytes(), nil
}

// inRepo reports whether dir is in a repository whose top lies within root.
func inRepo(ctx context.Context, root, dir string) bool {
	out, err := envGit(ctx, root, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}

	top, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		return false
	}

	rel, err := filepath.Rel(root, top)

	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// envStates holds which files of one deployment git tracks and which of
// them differ from HEAD, by their names within the deployment.
type envStates struct {
	versioned bool
	tracked   map[string]bool
	changed   map[string]bool
}

// of returns the state of the file name.
func (s envStates) of(name string) string {
	switch {
	case !s.versioned:
		return envStateUnversioned
	case s.changed[name] && s.tracked[name]:
		return envStateModified
	case !s.tracked[name]:
		return envStateUntracked
	}

	return envStateClean
}

// gitStates reads the states of the files of one deployment. A directory
// that git cannot read is unversioned.
func gitStates(ctx context.Context, root, deployment string) envStates {
	dir := filepath.Join(root, deployment)
	if !inRepo(ctx, root, dir) {
		return envStates{}
	}

	names := func(args ...string) (map[string]bool, bool) {
		out, err := envGit(ctx, root, dir, args...)
		if err != nil {
			return nil, false
		}

		set := map[string]bool{}

		for _, n := range strings.Split(string(out), "\x00") {
			if n != "" {
				set[n] = true
			}
		}

		return set, true
	}

	tracked, ok := names("ls-files", "-z", "--", ".")
	if !ok {
		return envStates{}
	}

	changed, ok := names("diff", "--name-only", "--no-ext-diff", "--no-textconv", "--relative", "-z", "HEAD", "--", ".")
	if !ok {
		// A repository with no commit has no HEAD, so every file it tracks
		// is a change.
		changed = maps.Clone(tracked)
	}

	return envStates{versioned: true, tracked: tracked, changed: changed}
}

// Log returns the commits that changed one file.
func (e EnvFiles) Log(ctx context.Context, req EnvFileRequest) (EnvFileLog, error) {
	out := EnvFileLog{Path: req.Path, Commits: []EnvFileCommit{}}

	root, dir, err := e.open()
	if err != nil {
		return out, err
	}

	if root == nil {
		return out, errEnvNotFound
	}
	defer func() { _ = root.Close() }()

	err = checkPath(root, req.Path)
	if err != nil {
		return out, err
	}

	fileDir := filepath.Join(dir, filepath.FromSlash(path.Dir(req.Path)))
	if !inRepo(ctx, dir, fileDir) {
		return out, nil
	}

	raw, err := envGit(ctx, dir, fileDir, "log", "-n", strconv.Itoa(EnvFileMaxCommits+1), "--no-decorate",
		"--no-show-signature", "-z", "--format=%H%x1f%ct%x1f%an%x1f%s", "--", path.Base(req.Path))
	if err != nil {
		// A repository with no commit has no history.
		return out, nil //nolint:nilerr // see above
	}

	for _, record := range strings.Split(string(raw), "\x00") {
		f := strings.SplitN(record, "\x1f", 4)
		if len(f) != 4 {
			continue
		}

		secs, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}

		if len(out.Commits) == EnvFileMaxCommits {
			out.Cut = true

			break
		}

		out.Tracked = true
		out.Commits = append(out.Commits, EnvFileCommit{
			SHA: f[0], Time: time.Unix(secs, 0).UTC(), Author: maskLine(f[2]), Subject: maskLine(f[3]),
		})
	}

	return out, nil
}

// blobAt returns the file name of dir as rev held it, and errEnvNotFound
// when rev held none. No filter or textconv runs on it.
func blobAt(ctx context.Context, root, dir, rev, name string) ([]byte, error) {
	spec := rev + ":./" + name

	raw, err := envGit(ctx, root, dir, "cat-file", "-s", spec)
	if err != nil {
		return nil, errEnvNotFound
	}

	size, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || size > EnvFileMaxBytes {
		return nil, errEnvTooLarge
	}

	return envGit(ctx, root, dir, "cat-file", "blob", spec)
}

// readAtRev returns the file as the commit req.Rev held it, beside the file
// as the commit's first parent held it, both masked.
func readAtRev(ctx context.Context, root *os.Root, dir string, req EnvFileRequest) (EnvFileContent, error) {
	err := checkPath(root, req.Path)
	if err != nil {
		return EnvFileContent{}, err
	}

	if !envRev.MatchString(req.Rev) {
		return EnvFileContent{}, errEnvRev
	}

	fileDir := filepath.Join(dir, filepath.FromSlash(path.Dir(req.Path)))
	if !inRepo(ctx, dir, fileDir) {
		return EnvFileContent{}, errEnvNotFound
	}

	name := path.Base(req.Path)

	body, err := blobAt(ctx, dir, fileDir, req.Rev, name)
	if err != nil {
		return EnvFileContent{}, err
	}

	now := maskEnvFile(body)
	out := EnvFileContent{
		Path: req.Path, Rev: req.Rev, Content: now.text, SHA256: envVersion(now.text, nil), Size: len(body),
		Masked: now.count, Withheld: now.withheld,
	}

	parent, err := blobAt(ctx, dir, fileDir, req.Rev+"^", name)

	switch {
	case EnvFileCode(err) == errEnvNotFound.code:
		return out, nil
	case err != nil:
		return EnvFileContent{}, err
	}

	before := maskEnvFile(parent)
	out.Previous = before.text
	out.Withheld = out.Withheld || before.withheld
	out.MaskedChanged = !maps.Equal(now.secrets, before.secrets)

	return out, nil
}
