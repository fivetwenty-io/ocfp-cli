package releaseverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// The GitHub locations of the published ocfp releases.
const (
	// DefaultDownloadBase is the prefix of every release asset's URL. An
	// asset's URL is the base, the tag, and the asset's name.
	DefaultDownloadBase = "https://github.com/fivetwenty-io/ocfp-cli/releases/download"
	// DefaultLatestURL answers with the newest published release.
	DefaultLatestURL = "https://api.github.com/repos/fivetwenty-io/ocfp-cli/releases/latest"
)

// fetchTimeout bounds every request a Source makes when its caller gives
// no client.
const fetchTimeout = 2 * time.Minute

// maxLatestAnswer bounds the latest-release answer, which carries the
// release's notes and its asset list.
const maxLatestAnswer = 1 << 20

// Source reads release files over HTTPS. Token, when set, goes only to
// the latest-release lookup, which the GitHub API rate-limits for an
// anonymous caller. Asset downloads never carry it.
type Source struct {
	Client       *http.Client
	DownloadBase string
	LatestURL    string
	Token        string
}

// DefaultSource reads the published ocfp releases on GitHub.
func DefaultSource(token string) Source {
	return Source{
		Client:       &http.Client{Timeout: fetchTimeout},
		DownloadBase: DefaultDownloadBase,
		LatestURL:    DefaultLatestURL,
		Token:        token,
	}
}

func (s Source) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}

	return &http.Client{Timeout: fetchTimeout}
}

// errNotFound marks an answer of 404, which a fetch reports as a missing
// part of the set rather than as a transport failure.
var errNotFound = errors.New("not found")

// get reads url, refusing an answer over limit bytes. A token, when
// given, goes in the Authorization header.
func (s Source) get(ctx context.Context, url, token string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build the request: %w", err)
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := s.client().Do(req) // #nosec G704 -- the URL is built from the configured base and a validated version
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errNotFound
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the server answered %s", resp.Status)
	}

	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read the answer: %w", err)
	}

	if int64(len(b)) > limit {
		return nil, fmt.Errorf("the answer is longer than %d bytes", limit)
	}

	return b, nil
}

// Latest returns the version of the newest published release, without
// its leading v. A request with a token that fails for any reason but a
// 404 is retried once without it, because a stale token fails where an
// anonymous request would succeed.
func (s Source) Latest(ctx context.Context) (string, error) {
	if s.LatestURL == "" {
		return "", refuse(CodeFetchFailed, "no latest-release address is configured")
	}

	b, err := s.get(ctx, s.LatestURL, s.Token, maxLatestAnswer)
	if err != nil && s.Token != "" && !errors.Is(err, errNotFound) {
		b, err = s.get(ctx, s.LatestURL, "", maxLatestAnswer)
	}

	if err != nil {
		return "", refuse(CodeFetchFailed, "read the latest release: %v", err)
	}

	var answer struct {
		TagName string `json:"tag_name"`
	}

	if err := json.Unmarshal(b, &answer); err != nil {
		return "", refuse(CodeFetchFailed, "the latest-release answer does not decode: %v", err)
	}

	version := strings.TrimPrefix(answer.TagName, "v")
	if !ValidVersion(version) {
		return "", refuse(CodeVersionInvalid, "the latest release's tag %q is not a release version", answer.TagName)
	}

	return version, nil
}

// Fetch reads the SHA256SUMS file of version and its signature set. A
// missing SHA256SUMS file means the release does not exist, and a
// missing signature set file refuses with CodeSetIncomplete.
func (s Source) Fetch(ctx context.Context, version string) (Files, error) {
	if !ValidVersion(version) {
		return Files{}, refuse(CodeVersionInvalid, "%q is not a release version", version)
	}

	if s.DownloadBase == "" {
		return Files{}, refuse(CodeFetchFailed, "no release download address is configured")
	}

	base := strings.TrimSuffix(s.DownloadBase, "/") + "/v" + version + "/"

	sums, err := s.get(ctx, base+SumsFile(version), "", MaxSums)
	if errors.Is(err, errNotFound) {
		return Files{}, refuse(CodeFetchFailed, "release %s has no %s; check that the release exists", version, SumsFile(version))
	}

	if err != nil {
		return Files{}, refuse(CodeFetchFailed, "read %s: %v", SumsFile(version), err)
	}

	f := Files{Sums: sums}
	targets := []struct {
		dst   *[]byte
		limit int64
	}{
		{&f.SumsSig, sigchain.MaxSignature},
		{&f.Statement, sigchain.MaxStatement},
		{&f.StatementSig, sigchain.MaxSignature},
		{&f.Revocation, sigchain.MaxRevocation},
		{&f.RevocationSig, sigchain.MaxSignature},
	}

	var missing []string

	for i, name := range SetFiles(version) {
		b, err := s.get(ctx, base+name, "", targets[i].limit)
		if errors.Is(err, errNotFound) {
			missing = append(missing, name)

			continue
		}

		if err != nil {
			return Files{}, refuse(CodeFetchFailed, "read %s: %v", name, err)
		}

		*targets[i].dst = b
	}

	if len(missing) > 0 {
		return Files{}, refuse(CodeSetIncomplete, "release %s has no %s", version, strings.Join(missing, ", "))
	}

	return f, nil
}

// Resolve finds the release to install and verifies it. An empty version
// means the newest published release. The check runs against trust and
// the clock reading now.
func Resolve(ctx context.Context, src Source, trust sigchain.Trust, version string, now time.Time) (Verified, error) {
	if len(trust.Roots) == 0 {
		return Verified{}, refuse(CodeRootMissing, "this binary has no release signing root built in")
	}

	if version == "" {
		latest, err := src.Latest(ctx)
		if err != nil {
			return Verified{}, err
		}

		version = latest
	}

	f, err := src.Fetch(ctx, version)
	if err != nil {
		return Verified{}, err
	}

	return Verify(trust, version, f, now)
}
