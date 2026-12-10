package commands

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// The codes `ocfp teardown rescue-export` refuses with. Each one is part
// of the command's contract with whoever reads its output, so none of them
// ever changes once it ships.
const (
	// codeRescueExportMissing is a bastion with no rescue marker for the
	// bloc, or whose marker names a rescue directory that is gone.
	codeRescueExportMissing = "TEARDOWN_RESCUE_EXPORT_MISSING"

	// codeRescueExportEmpty is a rescue directory that holds no file.
	codeRescueExportEmpty = "TEARDOWN_RESCUE_EXPORT_EMPTY"

	// codeRescueExportInvalid is a marker that does not parse or names a
	// directory outside the bloc's rescue, or a rescue that holds something
	// other than plain files and directories.
	codeRescueExportInvalid = "TEARDOWN_RESCUE_EXPORT_INVALID"

	// codeRescueExportMismatch is a rescue that no longer matches its
	// marker, or a copy whose files do not all match the bastion's.
	codeRescueExportMismatch = "TEARDOWN_RESCUE_EXPORT_MISMATCH"

	// codeRescueExportExists is an export directory that already exists.
	codeRescueExportExists = "TEARDOWN_RESCUE_EXPORT_EXISTS"

	// codeRescueExportFailed is a bastion that could not be reached, or a
	// local directory or file that could not be written.
	codeRescueExportFailed = "TEARDOWN_RESCUE_EXPORT_FAILED"

	// codeRescueExportUnsupported is a run on an operating system the
	// command does not support.
	codeRescueExportUnsupported = "TEARDOWN_RESCUE_EXPORT_UNSUPPORTED"
)

// rescueExportIncompleteSuffix is what an export directory's name carries
// until every file in it has been verified. A copy that fails keeps it.
const rescueExportIncompleteSuffix = ".incomplete"

// rescueExportTimeFormat names an export directory by the UTC time the
// export ran, as teardown.rescue names a rescue directory.
const rescueExportTimeFormat = "20060102T150405Z"

// rescueExportSentinel is the line each script prints before its answer, so
// that anything a login shell prints first is skipped.
const rescueExportSentinel = "ocfp-rescue-export:begin"

// The most the export reads: a marker, a listing, one file, the number of
// entries in a rescue, and the noise a login shell may print first.
const (
	rescueExportMarkerMax   = 1 << 20
	rescueExportListingMax  = 4 << 20
	rescueExportFileMax     = 64 << 20
	rescueExportEntriesMax  = 4096
	rescueExportPreambleMax = 64 << 10
)

// rescueExportStateHome is ocfp's state home on the bastion, as
// config.StateHome resolves it there: OCFP_HOME when set, else
// $XDG_STATE_HOME/ocfp, else ~/.local/state/ocfp.
const rescueExportStateHome = `${OCFP_HOME:-${XDG_STATE_HOME:-${HOME:-}/.local/state}/ocfp}`

// rescueExportPresent and rescueExportAbsent are the status line each
// script prints after the sentinel.
const (
	rescueExportPresent = "present"
	rescueExportAbsent  = "absent"
)

var (
	// rescueExportBlocPattern is a bloc name that is safe in a path.
	rescueExportBlocPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

	// rescueExportDirPattern is a rescue directory the bastion's shell may
	// be handed.
	rescueExportDirPattern = regexp.MustCompile(`^/[A-Za-z0-9/._@+-]+$`)

	// rescueExportNamePattern is one component of a rescued file's name.
	rescueExportNamePattern = regexp.MustCompile(`^[A-Za-z0-9._@+-]+$`)

	// rescueExportDigestPattern is a SHA-256 digest in hex.
	rescueExportDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// rescueExportError is a refusal of the export under one of the codes
// above. Its reason names files and paths, and never a file's contents or
// digest.
type rescueExportError struct {
	Code   string
	Reason string
	Err    error
}

func (e *rescueExportError) Error() string {
	if e.Err == nil {
		return e.Code + ": " + e.Reason
	}

	return e.Code + ": " + e.Reason + ": " + e.Err.Error()
}

func (e *rescueExportError) Unwrap() error {
	return e.Err
}

func rexpRefuse(code, format string, args ...any) *rescueExportError {
	return &rescueExportError{Code: code, Reason: fmt.Sprintf(format, args...)}
}

func rexpFailed(err error, format string, args ...any) *rescueExportError {
	return &rescueExportError{Code: codeRescueExportFailed, Reason: fmt.Sprintf(format, args...), Err: err}
}

// rescueRunner runs a shell script on the bloc's bastion and copies what
// the script prints to stdout. Tests replace it, so no test reaches a host.
type rescueRunner interface {
	Run(ctx context.Context, script string, stdout io.Writer) error
}

// sshRescueRunner runs each script over the ssh command `ocfp ssh bastion`
// builds, which checks the bastion's host key against known_hosts and
// refuses a key that changed.
type sshRescueRunner struct {
	route   sshRoute
	user    string
	keyPath string
	options string

	// stderr receives ssh's own messages and the script's errors.
	stderr io.Writer

	// run starts the command and waits for it. It is runShowingStderr
	// outside tests.
	run func(cmd *exec.Cmd, stderr io.Writer, bastionHost string) error
}

func (r *sshRescueRunner) Run(ctx context.Context, script string, stdout io.Writer) error {
	argv, err := buildSSHCommandForRoute(r.route, r.user, r.keyPath, r.options, nil, []string{script})
	if err != nil {
		return err
	}

	// buildSSHCommand answers an address, user, or key path that fails
	// validation with this inert command, which must not run.
	if len(argv) < 2 || argv[0] != "ssh" || slices.Equal(argv, []string{"ssh", "--help"}) {
		return fmt.Errorf("%w: the bastion address, the ssh user, or the key path is not valid", ErrInvalidSSHCommand)
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- the argv `ocfp ssh bastion` builds, from validated inputs
	cmd.Stdout = stdout

	return r.run(cmd, r.stderr, r.route.bastionHost())
}

// rescueExporter copies the bloc's verified rescue off its bastion into a
// new directory under root, and checks every file it copied.
type rescueExporter struct {
	bloc   string
	root   string
	runner rescueRunner
	now    func() time.Time
	out    io.Writer
}

// rescueMarker is the part of teardown.rescue's marker the export reads.
type rescueMarker struct {
	Dir   string `json:"dir"`
	Files []struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
}

// rescueCopied is one file of an export: its name in the rescue, its size,
// and its digest, which is never printed.
type rescueCopied struct {
	size   int64
	digest string
}

// export reads the marker and the rescue's digests on the bastion, copies
// the rescue into a new directory marked incomplete, checks every file
// against the bastion's digests, and only then gives the directory its
// final name.
func (x *rescueExporter) export(ctx context.Context) error {
	if !rescueExportBlocPattern.MatchString(x.bloc) {
		return rexpRefuse(codeRescueExportInvalid, "the bloc name %q cannot name a rescue", x.bloc)
	}

	marker, err := x.readMarker(ctx)
	if err != nil {
		return err
	}

	remote, err := x.listRescue(ctx, marker.Dir)
	if err != nil {
		return err
	}

	for _, f := range marker.Files {
		got, ok := remote[f.Name]

		switch {
		case !ok:
			return rexpRefuse(codeRescueExportMismatch, "the rescue in %s lacks %s, which its marker records; run teardown.rescue again", marker.Dir, f.Name)
		case got.digest != f.SHA256:
			return rexpRefuse(codeRescueExportMismatch, "%s in %s no longer matches the digest its marker records; run teardown.rescue again", f.Name, marker.Dir)
		}
	}

	final := filepath.Join(x.root, x.now().UTC().Format(rescueExportTimeFormat))
	staging := final + rescueExportIncompleteSuffix

	err = x.makeStaging(final, staging)
	if err != nil {
		return err
	}

	err = x.copyRescue(ctx, marker.Dir, staging)
	if err != nil {
		return err
	}

	local, err := digestTree(staging)
	if err != nil {
		return rexpFailed(err, "the copy in %s cannot be read back, and is left there marked incomplete", staging)
	}

	err = compareRescue(remote, local)
	if err != nil {
		return rexpRefuse(codeRescueExportMismatch, "%s; the copy is left in %s, marked incomplete", err.Error(), staging)
	}

	if _, err := os.Lstat(final); err == nil {
		return rexpRefuse(codeRescueExportExists, "%s appeared during the copy, so the verified copy stays in %s", final, staging)
	}

	err = os.Rename(staging, final)
	if err != nil {
		return rexpFailed(err, "the verified copy in %s cannot be renamed to %s", staging, final)
	}

	x.report(marker.Dir, final, local)

	return nil
}

// readMarker reads the bloc's rescue marker on the bastion and checks that
// it names a rescue directory of the bloc.
func (x *rescueExporter) readMarker(ctx context.Context) (*rescueMarker, error) {
	script := strings.Join([]string{
		"set -eu",
		`m="` + rescueExportStateHome + `/teardown/"` + shellQuote(x.bloc) + `"/rescue-verified"`,
		"printf '%s\\n' " + shellQuote(rescueExportSentinel),
		`if [ -f "$m" ]; then`,
		"printf '" + rescueExportPresent + "\\n'",
		`cat -- "$m"`,
		"else",
		"printf '" + rescueExportAbsent + "\\n'",
		"fi",
	}, "\n")

	present, body, err := x.ask(ctx, script, rescueExportMarkerMax, "the rescue marker")
	if err != nil {
		return nil, err
	}

	if !present {
		return nil, rexpRefuse(codeRescueExportMissing, "the bastion holds no rescue marker for bloc %s; run teardown.rescue first", x.bloc)
	}

	var m rescueMarker

	err = json.Unmarshal(body, &m)
	if err != nil {
		return nil, rexpRefuse(codeRescueExportInvalid, "the rescue marker of bloc %s does not parse; run teardown.rescue again", x.bloc)
	}

	err = x.checkMarker(&m)
	if err != nil {
		return nil, err
	}

	return &m, nil
}

// checkMarker refuses a marker whose directory is not one of the bloc's
// rescues, or whose files are not plain names with digests.
func (x *rescueExporter) checkMarker(m *rescueMarker) error {
	dir := m.Dir

	if !rescueExportDirPattern.MatchString(dir) || path.Clean(dir) != dir ||
		path.Base(path.Dir(dir)) != x.bloc || path.Base(path.Dir(path.Dir(dir))) != "rescue" {
		return rexpRefuse(codeRescueExportInvalid, "the rescue marker of bloc %s names a directory outside the bloc's rescue; run teardown.rescue again", x.bloc)
	}

	for _, f := range m.Files {
		if !validRescueName(f.Name) || !rescueExportDigestPattern.MatchString(f.SHA256) {
			return rexpRefuse(codeRescueExportInvalid, "the rescue marker of bloc %s records a file it cannot name or check; run teardown.rescue again", x.bloc)
		}
	}

	return nil
}

// listRescue reads the SHA-256 digest of every file in the rescue
// directory on the bastion.
func (x *rescueExporter) listRescue(ctx context.Context, dir string) (map[string]rescueCopied, error) {
	script := strings.Join([]string{
		"set -eu",
		"d=" + shellQuote(dir),
		"printf '%s\\n' " + shellQuote(rescueExportSentinel),
		`if [ ! -d "$d" ]; then printf '` + rescueExportAbsent + `\n'; exit 0; fi`,
		`cd -- "$d"`,
		"printf '" + rescueExportPresent + "\\n'",
		"if command -v sha256sum >/dev/null 2>&1; then h=sha256sum; else h='shasum -a 256'; fi",
		`find . -mindepth 1 ! -type f ! -type d -exec printf 'other %s\n' {} \;`,
		"find . -type f -exec $h {} +",
	}, "\n")

	present, body, err := x.ask(ctx, script, rescueExportListingMax, "the rescue's digests")
	if err != nil {
		return nil, err
	}

	if !present {
		return nil, rexpRefuse(codeRescueExportMissing, "the rescue directory %s that the marker names is gone; run teardown.rescue again", dir)
	}

	files, err := parseRescueListing(body, dir)
	if err != nil {
		return nil, err
	}

	if len(files) == 0 {
		return nil, rexpRefuse(codeRescueExportEmpty, "the rescue directory %s holds no file; run teardown.rescue again", dir)
	}

	return files, nil
}

// parseRescueListing reads the digests the listing script printed.
func parseRescueListing(body []byte, dir string) (map[string]rescueCopied, error) {
	files := map[string]rescueCopied{}

	for line := range strings.SplitSeq(strings.TrimRight(string(body), "\n"), "\n") {
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "other ") {
			return nil, rexpRefuse(codeRescueExportInvalid, "the rescue in %s holds %q, which is neither a file nor a directory", dir, strings.TrimPrefix(line, "other "))
		}

		// A digest, two characters, and the name. A name the hash tool had
		// to escape starts its line with a backslash and fails the digest.
		const digestLen = 64

		if len(line) < digestLen+3 || !rescueExportDigestPattern.MatchString(line[:digestLen]) {
			return nil, rexpRefuse(codeRescueExportInvalid, "the rescue in %s holds a file whose name cannot be copied safely", dir)
		}

		name, ok := cleanRescueName(line[digestLen+2:])
		if !ok {
			return nil, rexpRefuse(codeRescueExportInvalid, "the rescue in %s holds a file whose name cannot be copied safely", dir)
		}

		files[name] = rescueCopied{size: -1, digest: line[:digestLen]}

		if len(files) > rescueExportEntriesMax {
			return nil, rexpRefuse(codeRescueExportInvalid, "the rescue in %s holds more files than an export copies", dir)
		}
	}

	return files, nil
}

// ask runs script, skips anything printed before the sentinel, and returns
// whether the script found what it looked for and what it printed after.
func (x *rescueExporter) ask(ctx context.Context, script string, limit int, what string) (bool, []byte, error) {
	var buf cappedBuffer

	buf.limit = rescueExportPreambleMax + limit

	err := x.runner.Run(ctx, script, &buf)
	if err != nil {
		return false, nil, rexpFailed(err, "%s could not be read from the bastion of bloc %s", what, x.bloc)
	}

	if buf.over {
		return false, nil, rexpRefuse(codeRescueExportInvalid, "%s on the bastion is larger than an export reads", what)
	}

	r, err := afterSentinel(bytes.NewReader(buf.b.Bytes()))
	if err != nil {
		return false, nil, rexpFailed(err, "the bastion's answer for %s cannot be read", what)
	}

	status, err := r.ReadString('\n')
	if err != nil {
		return false, nil, rexpFailed(err, "the bastion's answer for %s ended early", what)
	}

	rest, err := io.ReadAll(r)
	if err != nil {
		return false, nil, rexpFailed(err, "the bastion's answer for %s cannot be read", what)
	}

	switch strings.TrimSuffix(status, "\n") {
	case rescueExportPresent:
		return true, rest, nil
	case rescueExportAbsent:
		return false, nil, nil
	}

	return false, nil, rexpFailed(nil, "the bastion's answer for %s is not one the export understands", what)
}

// makeStaging creates the directory the copy goes into, which carries the
// incomplete suffix until the copy is verified. Neither it nor the final
// export directory may exist.
func (x *rescueExporter) makeStaging(final, staging string) error {
	for _, p := range []string{final, staging} {
		_, err := os.Lstat(p)
		if err == nil {
			return rexpRefuse(codeRescueExportExists, "%s already exists, and an export never writes over one", p)
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return rexpFailed(err, "%s cannot be checked", p)
		}
	}

	err := os.MkdirAll(x.root, 0o700)
	if err != nil {
		return rexpFailed(err, "the export directory %s cannot be created", x.root)
	}

	err = os.Mkdir(staging, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return rexpRefuse(codeRescueExportExists, "%s already exists, and an export never writes over one", staging)
	}

	if err == nil {
		err = os.Chmod(staging, 0o700) // #nosec G302 -- a directory needs its search bit, and 0700 keeps it to its owner
	}

	if err != nil {
		return rexpFailed(err, "the export directory %s cannot be created", staging)
	}

	return nil
}

// copyRescue streams the rescue directory from the bastion as a tar and
// writes it into staging.
func (x *rescueExporter) copyRescue(ctx context.Context, dir, staging string) error {
	script := strings.Join([]string{
		"set -eu",
		"cd -- " + shellQuote(dir),
		"printf '%s\\n' " + shellQuote(rescueExportSentinel),
		"COPYFILE_DISABLE=1 tar -cf - .",
	}, "\n")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	pr, pw := io.Pipe()
	done := make(chan error, 1)

	go func() {
		err := x.runner.Run(ctx, script, pw)

		_ = pw.CloseWithError(err)
		done <- err
	}()

	xerr := extractRescue(pr, staging)
	if xerr != nil {
		cancel()

		_ = pr.CloseWithError(xerr)
	} else {
		// The tar's end leaves padding behind it, which the run must be
		// able to write before it can exit.
		_, _ = io.Copy(io.Discard, pr)
	}

	rerr := <-done

	var coded *rescueExportError

	switch {
	case errors.As(xerr, &coded):
		coded.Reason += fmt.Sprintf("; the copy is left in %s, marked incomplete", staging)

		return coded
	case rerr != nil:
		return rexpFailed(rerr, "the copy from the bastion of bloc %s stopped, and what arrived is left in %s, marked incomplete", x.bloc, staging)
	case xerr != nil:
		return rexpFailed(xerr, "the copy from the bastion of bloc %s cannot be read, and what arrived is left in %s, marked incomplete", x.bloc, staging)
	}

	return nil
}

// extractRescue writes the tar on r into dir. It takes only plain files
// and directories with plain names, and creates every directory 0700 and
// every file 0600, never over an existing one.
func extractRescue(r io.Reader, dir string) error {
	br, err := afterSentinel(r)
	if err != nil {
		return err
	}

	tr := tar.NewReader(br)

	for entries := 0; ; entries++ {
		if entries > rescueExportEntriesMax {
			return rexpRefuse(codeRescueExportInvalid, "the rescue holds more entries than an export copies")
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("read the rescue's tar: %w", err)
		}

		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		name, ok := cleanRescueName(hdr.Name)
		if name == "." {
			continue
		}

		if !ok {
			return rexpRefuse(codeRescueExportInvalid, "the rescue holds an entry whose name cannot be copied safely")
		}

		err = extractRescueEntry(tr, hdr, dir, name)
		if err != nil {
			return err
		}
	}
}

func extractRescueEntry(tr *tar.Reader, hdr *tar.Header, dir, name string) error {
	switch hdr.Typeflag {
	case tar.TypeDir:
		return makeRescueDirs(dir, name)
	case tar.TypeReg:
		if hdr.Size > rescueExportFileMax {
			return rexpRefuse(codeRescueExportInvalid, "the rescue file %s is larger than an export copies", name)
		}

		err := makeRescueDirs(dir, path.Dir(name))
		if err != nil {
			return err
		}

		return writeRescueFile(filepath.Join(dir, filepath.FromSlash(name)), tr)
	}

	return rexpRefuse(codeRescueExportInvalid, "the rescue holds %s, which is neither a file nor a directory", name)
}

// makeRescueDirs creates each directory of rel under dir that does not
// exist yet, 0700.
func makeRescueDirs(dir, rel string) error {
	if rel == "." {
		return nil
	}

	p := dir

	for part := range strings.SplitSeq(rel, "/") {
		p = filepath.Join(p, part)

		err := os.Mkdir(p, 0o700)
		if errors.Is(err, fs.ErrExist) {
			info, serr := os.Lstat(p)
			if serr == nil && info.IsDir() {
				continue
			}

			return rexpRefuse(codeRescueExportInvalid, "the rescue holds %s twice", rel)
		}

		if err == nil {
			err = os.Chmod(p, 0o700) // #nosec G302 -- a directory needs its search bit, and 0700 keeps it to its owner
		}

		if err != nil {
			return fmt.Errorf("create %s: %w", p, err)
		}
	}

	return nil
}

// writeRescueFile writes r to a new file at p, readable by its owner alone.
func writeRescueFile(p string, r io.Reader) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- a checked name under the export's own new directory
	if errors.Is(err, fs.ErrExist) {
		return rexpRefuse(codeRescueExportInvalid, "the rescue holds %s twice", filepath.Base(p))
	}

	if err != nil {
		return fmt.Errorf("create %s: %w", p, err)
	}

	err = f.Chmod(0o600)
	if err == nil {
		_, err = io.Copy(f, io.LimitReader(r, rescueExportFileMax))
	}

	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}

	return nil
}

// digestTree reads the size and SHA-256 digest of every file under dir,
// through a root that no symlink can lead out of.
func digestTree(dir string) (map[string]rescueCopied, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("read back the copy: %w", err)
	}

	defer func() { _ = root.Close() }()

	out := map[string]rescueCopied{}
	tree := root.FS()

	err = fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		if !d.Type().IsRegular() {
			out[name] = rescueCopied{size: -1, digest: ""}

			return nil
		}

		f, err := tree.Open(name)
		if err != nil {
			return fmt.Errorf("open %s: %w", name, err)
		}

		h := sha256.New()
		n, err := io.Copy(h, f)

		_ = f.Close()

		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}

		out[name] = rescueCopied{size: n, digest: hex.EncodeToString(h.Sum(nil))}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read back the copy: %w", err)
	}

	return out, nil
}

// compareRescue names the first file, in name order, that the copy lacks,
// that does not match the bastion's digest, or that the bastion did not
// list.
func compareRescue(remote, local map[string]rescueCopied) error {
	names := make([]string, 0, len(remote)+len(local))

	for n := range remote {
		names = append(names, n)
	}

	for n := range local {
		if _, ok := remote[n]; !ok {
			names = append(names, n)
		}
	}

	slices.Sort(names)

	for _, n := range names {
		want, inRemote := remote[n]
		got, inLocal := local[n]

		switch {
		case !inLocal:
			return fmt.Errorf("%s did not arrive in the copy", n)
		case !inRemote:
			return fmt.Errorf("%s arrived in the copy but is not in the bastion's rescue", n)
		case got.digest != want.digest:
			return fmt.Errorf("%s in the copy does not match the bastion's digest", n)
		}
	}

	return nil
}

// report prints each exported file's name and size, and a summary. It
// never prints a file's contents or digest.
func (x *rescueExporter) report(from, to string, files map[string]rescueCopied) {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}

	slices.Sort(names)

	var total int64

	_, _ = fmt.Fprintf(x.out, "Exported the rescue of bloc %s from %s on its bastion:\n", x.bloc, from)

	for _, n := range names {
		total += files[n].size
		_, _ = fmt.Fprintf(x.out, "  %s  %d bytes\n", n, files[n].size)
	}

	_, _ = fmt.Fprintf(x.out, "Copied %d files, %d bytes in all, to %s. Every file's SHA-256 matches the bastion's copy.\n", len(names), total, to)
	_, _ = fmt.Fprintf(x.out, "These files hold the mgmt director's credentials. Keep them private, and shred them once the bloc no longer needs them.\n")
}

// validRescueName reports whether name is a relative, slash-separated
// name whose every part is plain.
func validRescueName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") {
		return false
	}

	for part := range strings.SplitSeq(name, "/") {
		if part == "." || part == ".." || !rescueExportNamePattern.MatchString(part) {
			return false
		}
	}

	return true
}

// cleanRescueName turns a name as tar or find prints it, such as ./a/b or
// ./a/, into a/b, and reports whether it is a plain name. The rescue's own
// top directory comes back as ".".
func cleanRescueName(name string) (string, bool) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	if trimmed == "" || trimmed == "." {
		return ".", false
	}

	if path.Clean(trimmed) != trimmed || !validRescueName(trimmed) {
		return "", false
	}

	return trimmed, true
}

// afterSentinel reads r up to and including the sentinel line, and returns
// a reader positioned after it.
func afterSentinel(r io.Reader) (*bufio.Reader, error) {
	br := bufio.NewReader(r)

	var read int

	for read <= rescueExportPreambleMax {
		line, err := br.ReadString('\n')
		read += len(line)

		if strings.TrimSuffix(line, "\n") == rescueExportSentinel {
			return br, nil
		}

		if err != nil {
			return nil, errors.New("the bastion's answer lacks the line that starts it")
		}
	}

	return nil, errors.New("the bastion printed too much before its answer")
}

// cappedBuffer keeps the first limit bytes written to it and notes whether
// more came. It never fails a write, so the writer is never cut off early.
type cappedBuffer struct {
	b     bytes.Buffer
	limit int
	over  bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.limit - c.b.Len()
	if len(p) > room {
		c.over = true

		if room > 0 {
			_, _ = c.b.Write(p[:room])
		}

		return len(p), nil
	}

	_, _ = c.b.Write(p)

	return len(p), nil
}

// rescueExportOptions is what the command's flags say.
type rescueExportOptions struct {
	to string
}

func newTeardownRescueExportCmd() *cobra.Command {
	var (
		opts       rescueExportOptions
		user       string
		key        string
		sshOptions string
	)

	//nolint:exhaustruct // Using zero values for optional fields
	cmd := &cobra.Command{
		Use:   "rescue-export",
		Short: "Copy the bloc's verified teardown rescue off its bastion",
		Long: `Rescue-export copies the rescue that teardown.rescue wrote on the bloc's
bastion to this machine. That rescue holds the mgmt director's create-env
state, vars, and manifest, and exports of the bloc's config and exodus
secrets, so it holds credentials.

The command reaches the bastion the way 'ocfp ssh bastion' does, with the
same key, user, and host key check. It reads the bloc's rescue marker,
<state>/teardown/<bloc>/rescue-verified on the bastion, and refuses when
there is none, when the rescue directory it names is gone or empty, or when
a file no longer matches the digest the marker records.

The copy goes into a new directory named for the UTC time of the export,
under --to, or by default under the bloc's local state in
~/.local/state/ocfp/<bloc>/rescue, which OCFP_HOME or XDG_STATE_HOME moves
when set. The directory is created mode 0700 and
every file 0600, and an existing export is never written over. Each file's
SHA-256 is checked against the bastion's copy. Until every file matches, the
directory's name ends in .incomplete, and a copy that fails keeps that name.

The command prints only file names, sizes, and a summary, never a file's
contents. It runs on macOS and Linux.

Refusal codes: TEARDOWN_RESCUE_EXPORT_MISSING, TEARDOWN_RESCUE_EXPORT_EMPTY,
TEARDOWN_RESCUE_EXPORT_INVALID, TEARDOWN_RESCUE_EXPORT_MISMATCH,
TEARDOWN_RESCUE_EXPORT_EXISTS, TEARDOWN_RESCUE_EXPORT_FAILED, and
TEARDOWN_RESCUE_EXPORT_UNSUPPORTED.`,
		Example: `  # Copy the rescue into the bloc's local state
  ocfp --bloc production teardown rescue-export

  # Copy it into a directory of your choosing
  ocfp --bloc production teardown rescue-export --to /secure/rescues`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTeardownRescueExport(cmd, opts)
		},
	}

	cmd.Flags().StringVar(&opts.to, "to", "", "directory the export's new timestamped directory goes in (default: the bloc's local state)")
	cmd.Flags().StringVar(&user, "user", "ubuntu", "username for SSH login")
	cmd.Flags().StringVar(&key, "key", "", "path to SSH private key")
	cmd.Flags().StringVar(&sshOptions, "ssh-options", "", "additional SSH options")

	bindFlagsOnRun(cmd, map[string]string{
		"ssh.user":    "user",
		"ssh.key":     "key",
		"ssh.options": "ssh-options",
	})

	return cmd
}

func runTeardownRescueExport(cmd *cobra.Command, opts rescueExportOptions) error {
	cmd.SilenceUsage = true

	if !rescueExportSupported {
		return rexpRefuse(codeRescueExportUnsupported, "rescue-export runs on macOS and Linux, so run it from one of those")
	}

	bloc := viper.GetString("bloc")
	if bloc == "" {
		return ErrBlocIsRequired
	}

	if !rescueExportBlocPattern.MatchString(bloc) {
		return rexpRefuse(codeRescueExportInvalid, "the bloc name %q cannot name a rescue", bloc)
	}

	root := opts.to
	if root == "" {
		home := config.StateHome()
		if home == "" {
			return rexpFailed(config.ErrOcfpHomeNotFound, "the bloc's local state directory cannot be found, so name one with --to")
		}

		root = filepath.Join(home, bloc, "rescue")
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	sshCfg := &sshConfig{
		BlocName: bloc,
		User:     viper.GetString("ssh.user"),
		KeyPath:  viper.GetString("ssh.key"),
		Options:  viper.GetString("ssh.options"),
		Target:   sshTargetNameBastion,
		Kind:     sshTargetBastion,
	}

	route, keyPath, err := resolveSSHSession(ctx, sshCfg, false, cmd.ErrOrStderr())
	if err != nil {
		return rexpFailed(err, "the bastion of bloc %s cannot be reached", bloc)
	}

	x := &rescueExporter{
		bloc: bloc,
		root: root,
		runner: &sshRescueRunner{
			route:   route,
			user:    sshCfg.User,
			keyPath: keyPath,
			options: sshCfg.Options,
			stderr:  cmd.ErrOrStderr(),
			run:     runShowingStderr,
		},
		now: time.Now,
		out: cmd.OutOrStdout(),
	}

	return x.export(ctx)
}
