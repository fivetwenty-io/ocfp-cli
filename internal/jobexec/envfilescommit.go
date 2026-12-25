package jobexec

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// envSubjectMax is the longest commit subject, in characters.
	envSubjectMax = 48

	// envCommitTimeout bounds the commit, which runs the repository's hooks.
	envCommitTimeout = time.Minute

	// envCommitter is the name of the committer of every save. The author
	// names the person who asked for it, and neither has an address.
	envCommitter = "ocfp"
)

// envAuthor is the form of the id of the person a save is made for.
var envAuthor = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

var (
	errEnvSubject     = envFileError{"ENVFILE_SUBJECT_INVALID"}
	errEnvAuthor      = envFileError{"ENVFILE_AUTHOR_INVALID"}
	errEnvChanged     = envFileError{"ENVFILE_CHANGED"}
	errEnvUncommitted = envFileError{"ENVFILE_UNCOMMITTED"}
	errEnvWithheld    = envFileError{"ENVFILE_WITHHELD"}
	errEnvUnparseable = envFileError{"ENVFILE_UNPARSEABLE"}
	errEnvLiteral     = envFileError{"ENVFILE_SECRET_LITERAL"}
	errEnvUnmatched   = envFileError{"ENVFILE_MASK_UNMATCHED"}
	errEnvUnchanged   = envFileError{"ENVFILE_UNCHANGED"}
	errEnvCommit      = envFileError{"ENVFILE_COMMIT_FAILED"}
)

// EnvFileCommitRequest is a save of one file. Base is the SHA256 that the
// read gave, Content is the whole file as the person left it, with the
// masked values still masked, and Author is the id of the person.
type EnvFileCommitRequest struct {
	Path    string
	Base    string
	Subject string
	Author  string
	Content []byte
}

// EnvFileCommitted names what a save made.
type EnvFileCommitted struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Commit string `json:"commit"`
}

// Commit writes Content over the file that Path names and commits that one
// path. It puts each masked value back from the file on disk, and refuses
// the save when the file changed since the read, when a mask cannot be
// matched, and when the save would add a literal secret. The commit stays on
// this host, and nothing is pushed.
func (e EnvFiles) Commit(ctx context.Context, req EnvFileCommitRequest) (EnvFileCommitted, error) {
	var none EnvFileCommitted

	if !envSubjectValid(req.Subject) {
		return none, errEnvSubject
	}

	if !envAuthor.MatchString(req.Author) {
		return none, errEnvAuthor
	}

	root, dir, err := e.open()
	if err != nil {
		return none, err
	}

	if root == nil {
		return none, errEnvNotFound
	}
	defer func() { _ = root.Close() }()

	body, info, err := readEnvFileInfo(root, req.Path)
	if err != nil {
		return none, err
	}

	if envVersion(maskEnvFile(body).text, info) != req.Base {
		return none, errEnvChanged
	}

	deployment, rest, _ := strings.Cut(req.Path, "/")
	if gitStates(ctx, dir, deployment).of(rest) != envStateClean {
		return none, errEnvUncommitted
	}

	next, err := envRestore(body, req.Content)
	if err != nil {
		return none, err
	}

	err = replaceEnvFile(root, req.Path, body, next)
	if err != nil {
		return none, err
	}

	repo := filepath.Join(dir, deployment)

	err = envCommit(ctx, dir, repo, rest, req)
	if err != nil {
		// The file is put back with its time, so a refused save changes
		// nothing and can be sent again.
		undo := replaceEnvFile(root, req.Path, next, body)
		if undo == nil {
			undo = root.Chtimes(req.Path, time.Time{}, info.ModTime())
		}

		if undo != nil {
			return none, fmt.Errorf("%w, and the file could not be put back: %w", errEnvCommit, undo)
		}

		return none, errEnvCommit
	}

	head, err := envGit(ctx, dir, repo, "rev-parse", "HEAD")
	if err != nil {
		return none, fmt.Errorf("read the new commit: %w", err)
	}

	saved, info, err := readEnvFileInfo(root, req.Path)
	if err != nil {
		return none, err
	}

	return EnvFileCommitted{
		Path: req.Path, SHA256: envVersion(maskEnvFile(saved).text, info), Commit: strings.TrimSpace(string(head)),
	}, nil
}

// envSubjectValid reports whether s may be a commit subject. The subject is
// recorded with the job, so it may assign no secret.
func envSubjectValid(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= envSubjectMax &&
		!strings.ContainsFunc(s, unicode.IsControl) && maskLine(s) == s
}

// envCommit commits the one file rest of the repository at repo. The
// repository's hooks run, and their output is dropped, because a hook may
// print what the file holds.
func envCommit(ctx context.Context, root, repo, rest string, req EnvFileCommitRequest) error {
	ctx, cancel := context.WithTimeout(ctx, envCommitTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "-C", repo, "--no-pager", "-c", "core.fsmonitor=false", //nolint:gosec // fixed flags, a checked subject, and a checked name after "--"
		"-c", "commit.gpgsign=false", "commit", "--quiet", "--only", "--cleanup=verbatim", "-m", req.Subject, "--", rest)

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	cmd.Env = append(cmd.Env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(root),
		"GIT_AUTHOR_NAME="+req.Author, "GIT_AUTHOR_EMAIL=",
		"GIT_COMMITTER_NAME="+envCommitter, "GIT_COMMITTER_EMAIL=")

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("git commit: %w", err)
	}

	return nil
}

// replaceEnvFile writes body over name through a new file and a rename, so
// no reader sees part of it. It refuses when name no longer holds was.
func replaceEnvFile(root *os.Root, name string, was, body []byte) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("stat the file: %w", err)
	}

	suffix := make([]byte, 8)

	_, err = rand.Read(suffix)
	if err != nil {
		return fmt.Errorf("name a temporary file: %w", err)
	}

	tmp := path.Join(path.Dir(name), "."+path.Base(name)+"."+hex.EncodeToString(suffix))

	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(0o600))
	if err != nil {
		return fmt.Errorf("make a temporary file: %w", err)
	}
	defer func() { _ = root.Remove(tmp) }()

	_, err = f.Write(body)
	if err == nil {
		err = f.Chmod(info.Mode().Perm())
	}

	if err == nil {
		err = f.Sync()
	}

	cerr := f.Close()
	if err == nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("write the temporary file: %w", err)
	}

	now, err := readEnvFile(root, name)
	if err != nil {
		return err
	}

	if !bytes.Equal(now, was) {
		return errEnvChanged
	}

	err = root.Rename(tmp, name)
	if err != nil {
		return fmt.Errorf("put the new file in place: %w", err)
	}

	return nil
}

// envSegment is a line of a masked file that may stand for hidden lines, by
// where it sits and what it shows.
type envSegment struct{ at, shown string }

// envRestore returns the file that a save of content over current makes. A
// line that shows a mask, or that stands for dropped lines, takes back the
// lines it stands for in current. It is matched by its YAML path and its
// text, and lines that share both are matched in order.
func envRestore(current, content []byte) ([]byte, error) {
	if len(content) > EnvFileMaxBytes {
		return nil, errEnvTooLarge
	}

	crlf := strings.Contains(string(current), "\r\n")
	before := strings.ReplaceAll(string(current), "\r\n", "\n")
	after := strings.ReplaceAll(string(content), "\r\n", "\n")

	was := maskEnvFile([]byte(before))
	if was.withheld {
		return nil, errEnvWithheld
	}

	stands := map[envSegment][]string{}

	for i, at := range envLinePaths(was.lines) {
		k := envSegment{at, was.lines[i]}
		stands[k] = append(stands[k], was.orig[i])
	}

	lines := strings.Split(after, "\n")
	paths := envLinePaths(lines)

	count := map[envSegment]int{}
	for i, line := range lines {
		count[envSegment{paths[i], line}]++
	}

	seen := map[envSegment]int{}

	for i, line := range lines {
		k := envSegment{paths[i], line}

		held, ok := stands[k]
		if !ok {
			if strings.Contains(line, envMarker) {
				return nil, errEnvUnmatched
			}

			continue
		}

		n := seen[k]
		seen[k]++

		same := !slices.ContainsFunc(held, func(o string) bool { return o != held[0] })

		switch {
		case same && held[0] == line:
			// The line stands for itself.
		case count[k] > len(held) || !same && count[k] != len(held):
			return nil, errEnvUnmatched
		default:
			lines[i] = held[n]
		}
	}

	next := strings.Join(lines, "\n")

	err := envNoNewSecret(was, next)
	if err != nil {
		return nil, err
	}

	if crlf {
		next = strings.ReplaceAll(next, "\n", "\r\n")
	}

	switch {
	case len(next) > EnvFileMaxBytes:
		return nil, errEnvTooLarge
	case next == string(current):
		return nil, errEnvUnchanged
	}

	return []byte(next), nil
}

// envNoNewSecret refuses next when it holds a literal secret that the file
// did not already hold, on a line that the file did not already have.
func envNoNewSecret(was envMasked, next string) error {
	if _, err := envDocuments([]byte(next)); err != nil {
		return errEnvUnparseable
	}

	is := maskEnvFile([]byte(next))
	if is.withheld {
		return errEnvLiteral
	}

	held := map[string]bool{}
	for i := range was.orig {
		held[was.orig[i]] = true
	}

	for i := range is.orig {
		if is.orig[i] != is.lines[i] && !held[is.orig[i]] {
			return errEnvLiteral
		}
	}

	values := map[string]bool{}
	for _, v := range was.secrets {
		values[v] = true
	}

	for _, v := range is.secrets {
		if !values[v] {
			return errEnvLiteral
		}
	}

	return nil
}

// envLinePaths names where each line sits in its YAML document. A list item
// is named by the text of its first line, so it keeps its name when an item
// before it comes or goes.
func envLinePaths(lines []string) []string {
	type frame struct {
		weight int
		name   string
	}

	var (
		stack []frame
		doc   int
	)

	out := make([]string, len(lines))

	join := func() string {
		parts := make([]string, 0, 1+len(stack))
		parts = append(parts, strconv.Itoa(doc))

		for _, f := range stack {
			parts = append(parts, f.name)
		}

		return strings.Join(parts, "\x00")
	}

	push := func(weight int, name string) {
		for len(stack) > 0 && stack[len(stack)-1].weight >= weight {
			stack = stack[:len(stack)-1]
		}

		stack = append(stack, frame{weight, name})
	}

	for i, line := range lines {
		body, _ := splitComment(line)
		rest := strings.TrimSpace(body)

		if rest == "---" {
			stack, doc = nil, doc+1
		}

		if rest == "" || rest == "---" {
			out[i] = join()

			continue
		}

		col := indentOf(body)

		// An item sits one step inside the key of its own column.
		for rest == "-" || strings.HasPrefix(rest, "- ") {
			push(2*col+1, strings.TrimSpace(line))

			next := strings.TrimLeft(rest[1:], " ")
			col += len(rest) - len(next)
			rest = next
		}

		if m := envKeyLine.FindStringSubmatch(rest); m != nil {
			push(2*col, strings.Trim(m[2], `"'`))
		}

		out[i] = join()
	}

	return out
}
