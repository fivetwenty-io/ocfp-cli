package workerunit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The sources of an enrollment address, in the order the CLI asks them.
// The environment and the bloc's own config come first, and the caller
// reads both through the config package. The user settings file, the
// workstation's records, and the other bastions follow.
const (
	SourceUserSettings = "the user settings file"
	SourceRecords      = "this workstation's records"
	SourcePeer         = "the bastion of bloc"
	SourceOwnBastion   = "this bloc's bastion"
)

// RecordFile is the name of the copy of a bloc's enrollment address that
// the CLI keeps in that bloc's data directory. Only the CLI writes it, so
// the CLI trusts it as a source.
const RecordFile = "enrollment"

var (
	// ErrNoEnrollmentAddress reports that no source names an enrollment
	// address. A full bootstrap installs the enrollment service and leaves
	// it stopped, and the narrow worker mode refuses.
	ErrNoEnrollmentAddress = errors.New("no enrollment address is set for this bloc")

	// ErrEnrollmentAmbiguous reports sources that name more than one
	// enrollment address. Which org a bloc enrolls in is a person's
	// decision, so the CLI never guesses.
	ErrEnrollmentAmbiguous = errors.New("this workstation knows more than one enrollment address")
)

// Candidate is one enrollment address a source holds. Bloc names the bloc
// whose record or bastion held it, and Raw is the address as it was read.
type Candidate struct {
	Source string
	Bloc   string
	Raw    string
}

// Sources are what Locate asks, in order. Setting is what the environment
// or the bloc's config set, and SettingSource names which of the two.
// Peers reads the enrollment files on the bastions of the workstation's
// other blocs, and it is called only when the records leave the answer
// open or need a check.
type Sources struct {
	Setting       string
	SettingSource string
	UserSettings  string
	Records       []Candidate
	Peers         func(ctx context.Context) []Candidate

	// Own reads the enrollment file on the bastion this run sets up, left
	// there by an earlier enrollment. It is the last resort, called only
	// when nothing else names an address, so a bloc whose config names
	// only itself still finds the address its own bastion holds.
	Own func(ctx context.Context) []Candidate
}

// Located is the address Locate settled on. Source names where it came
// from, and Peer the bloc whose bastion supplied it, when one did. Record
// is set when the caller must keep the address as this bloc's record,
// because it came from another bastion. Skipped lists the candidates that
// were passed over because they don't hold to the address's form.
type Located struct {
	Address enroll.Address
	Raw     string
	Source  string
	Peer    string
	Record  bool
	Skipped []Candidate
}

// Locate finds the enrollment address as the bootstrap does. The first of
// the environment, the bloc's config, and the user settings file that
// sets an address settles it, and an address there that doesn't parse is
// an error. Otherwise the workstation's records and the other bastions
// decide. One distinct record settles it once no bastion disagrees, and
// with no record, one distinct address across the bastions settles it,
// which the caller then records. Any disagreement, or more than one
// address, is ErrEnrollmentAmbiguous. With nothing found it returns
// ErrNoEnrollmentAddress, once the enrollment file on the bloc's own
// bastion has been asked last. Addresses are compared as whole strings.
func Locate(ctx context.Context, s Sources) (Located, error) {
	for _, set := range []Candidate{
		{Source: s.SettingSource, Raw: s.Setting},
		{Source: SourceUserSettings, Raw: s.UserSettings},
	} {
		raw := strings.TrimSpace(set.Raw)
		if raw == "" {
			continue
		}

		a, err := enroll.ParseAddress(raw)
		if err != nil {
			return Located{}, fmt.Errorf("the enrollment address in %s: %w", set.Source, err)
		}

		return Located{Address: a, Raw: raw, Source: set.Source}, nil
	}

	var out Located

	records := out.distinct(s.Records)

	if len(records) > 1 {
		return Located{}, ambiguous(records)
	}

	var peers []Candidate
	if s.Peers != nil {
		peers = out.distinct(s.Peers(ctx))
	}

	if len(records) == 1 {
		for _, p := range peers {
			if p.Raw != records[0].Raw {
				return Located{}, ambiguous(append(records, peers...))
			}
		}

		a, _ := enroll.ParseAddress(records[0].Raw)
		out.Address, out.Raw, out.Source = a, records[0].Raw, SourceRecords

		return out, nil
	}

	switch len(peers) {
	case 0:
		return out.fromOwnBastion(ctx, s)
	case 1:
		a, _ := enroll.ParseAddress(peers[0].Raw)
		out.Address, out.Raw, out.Source, out.Peer, out.Record = a, peers[0].Raw, SourcePeer, peers[0].Bloc, true

		return out, nil
	default:
		return Located{}, ambiguous(peers)
	}
}

// fromOwnBastion settles the address from the enrollment file on this
// bloc's own bastion, the last resort. More than one distinct address
// cannot come from one file, so a single candidate settles it.
func (l *Located) fromOwnBastion(ctx context.Context, s Sources) (Located, error) {
	if s.Own == nil {
		return Located{}, ErrNoEnrollmentAddress
	}

	own := l.distinct(s.Own(ctx))
	if len(own) == 0 {
		return Located{}, ErrNoEnrollmentAddress
	}

	a, _ := enroll.ParseAddress(own[0].Raw)
	l.Address, l.Raw, l.Source, l.Record = a, own[0].Raw, SourceOwnBastion, true

	return *l, nil
}

// distinct returns one candidate per distinct address that parses, in a
// stable order, and records the rest as skipped.
func (l *Located) distinct(cs []Candidate) []Candidate {
	seen := map[string]bool{}

	var out []Candidate

	for _, c := range cs {
		c.Raw = strings.TrimSpace(c.Raw)
		if c.Raw == "" {
			continue
		}

		if _, err := enroll.ParseAddress(c.Raw); err != nil {
			l.Skipped = append(l.Skipped, c)

			continue
		}

		if !seen[c.Raw] {
			seen[c.Raw] = true

			out = append(out, c)
		}
	}

	sort.SliceStable(out, func(i, j int) bool { return out[i].Raw < out[j].Raw })

	return out
}

// ambiguous names each distinct address by its org and its UI host, and
// where it was found, which are not secret.
func ambiguous(cs []Candidate) error {
	seen := map[string]bool{}

	var names []string

	for _, c := range cs {
		a, err := enroll.ParseAddress(c.Raw)
		if err != nil {
			continue
		}

		where := c.Source
		if c.Bloc != "" {
			where += " " + c.Bloc
		}

		name := fmt.Sprintf("org %s at %s, from %s", a.Org, a.UIHost, where)
		if !seen[name] {
			seen[name] = true

			names = append(names, name)
		}
	}

	return fmt.Errorf("%w (%s). Run the command that the bloc's Workers tab shows, "+
		"or set bastion.worker.enrollment in the bloc's config or OCFP_WORKER_ENROLLMENT, "+
		"to the address for the org this bloc belongs to", ErrEnrollmentAmbiguous, strings.Join(names, "; "))
}

// maxUserSettings bounds the user settings file, which is the CLI's whole
// config and holds every bloc, so it is bounded far above the
// enrollment's own small files.
const maxUserSettings = 8 << 20

// userSettings is the part of the user settings file that names an
// enrollment address.
type userSettings struct {
	Bastion struct {
		Worker struct {
			Enrollment string `yaml:"enrollment"`
		} `yaml:"worker"`
	} `yaml:"bastion"`
}

// ReadUserSetting returns the enrollment address that the user settings
// file at path sets under bastion.worker.enrollment, or the empty string
// when the file or the key is missing. A file that doesn't parse is an
// error, because a setting that can't be read must not read as no
// setting.
func ReadUserSetting(path string) (string, error) {
	b, err := readBounded(path, maxUserSettings)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", err
	}

	var s userSettings
	if err := yaml.Unmarshal(b, &s); err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}

	return strings.TrimSpace(s.Bastion.Worker.Enrollment), nil
}

// ReadRecords returns the enrollment addresses this workstation recorded,
// one per bloc directory under dataHome that holds a record. A record
// that can't be read is passed over, since Locate also passes over one
// that doesn't parse.
func ReadRecords(dataHome string) []Candidate {
	if dataHome == "" {
		return nil
	}

	entries, err := os.ReadDir(dataHome)
	if err != nil {
		return nil
	}

	var out []Candidate

	for _, e := range entries {
		if !e.IsDir() || !enroll.ValidBloc(e.Name()) {
			continue
		}

		b, err := readBounded(filepath.Join(dataHome, e.Name(), RecordFile), enroll.MaxAddress+1)
		if err != nil {
			continue
		}

		out = append(out, Candidate{Source: SourceRecords, Bloc: e.Name(), Raw: strings.TrimSpace(string(b))})
	}

	return out
}

// WriteRecord keeps raw as bloc's record under dataHome, replacing any
// earlier one. raw must be a valid enrollment address.
func WriteRecord(dataHome, bloc, raw string) error {
	if dataHome == "" {
		return errors.New("recording the enrollment address: no data directory is known")
	}

	if !enroll.ValidBloc(bloc) {
		return fmt.Errorf("recording the enrollment address: %w: %q", ErrInvalidBloc, bloc)
	}

	if _, err := enroll.ParseAddress(raw); err != nil {
		return fmt.Errorf("recording the enrollment address: %w", err)
	}

	dir := filepath.Join(dataHome, bloc)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("recording the enrollment address: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+RecordFile+".*")
	if err != nil {
		return fmt.Errorf("recording the enrollment address: %w", err)
	}

	name := tmp.Name()

	_, werr := io.WriteString(tmp, strings.TrimSpace(raw)+"\n")
	cerr := tmp.Close()

	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(name)

		return fmt.Errorf("recording the enrollment address: %w", err)
	}

	if err := os.Rename(name, filepath.Join(dir, RecordFile)); err != nil {
		_ = os.Remove(name)

		return fmt.Errorf("recording the enrollment address: %w", err)
	}

	return nil
}

// readBounded reads a regular file of at most limit bytes.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the caller names a file of its own
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}

	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is longer than %d bytes", path, limit)
	}

	return b, nil
}
