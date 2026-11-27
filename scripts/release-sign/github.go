package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The bounds of the GitHub API answers a re-signing run reads.
const (
	perPage        = 100
	maxPages       = 50
	maxListAnswer  = 8 << 20
	maxAssetAnswer = 64 << 10
)

// ghRelease is the part of a GitHub release the re-signing run reads.
type ghRelease struct {
	ID        int64     `json:"id"`
	TagName   string    `json:"tag_name"`
	Draft     bool      `json:"draft"`
	UploadURL string    `json:"upload_url"`
	Assets    []ghAsset `json:"assets"`
}

// ghAsset is the part of a release asset the re-signing run reads. URL is
// the asset's API address, which reads, renames, and deletes it.
type ghAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// ghClient talks to the GitHub REST API for one repository with a token
// that may write its releases.
type ghClient struct {
	http  *http.Client
	api   string
	repo  string
	token string
}

func (c ghClient) do(ctx context.Context, method, target, accept, contentType string, body []byte, limit int64) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, fmt.Errorf("build the %s request: %w", method, err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-Github-Api-Version", "2022-11-28")

	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req) // #nosec G704 -- the GitHub API address and the addresses it returned
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, redactQuery(target), err)
	}
	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s %s: read the answer: %w", method, redactQuery(target), err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%s %s: the API answered %s", method, redactQuery(target), resp.Status)
	}

	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s %s: the answer is longer than %d bytes", method, redactQuery(target), limit)
	}

	return b, nil
}

// redactQuery drops a URL's query, so an error names only the resource.
func redactQuery(target string) string {
	before, _, _ := strings.Cut(target, "?")

	return before
}

// releases lists every release of the repository, drafts included, a
// page at a time.
func (c ghClient) releases(ctx context.Context) ([]ghRelease, error) {
	var all []ghRelease

	for page := 1; page <= maxPages; page++ {
		target := fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d", strings.TrimSuffix(c.api, "/"), c.repo, perPage, page)

		b, err := c.do(ctx, http.MethodGet, target, "application/vnd.github+json", "", nil, maxListAnswer)
		if err != nil {
			return nil, err
		}

		var got []ghRelease
		if err := json.Unmarshal(b, &got); err != nil {
			return nil, fmt.Errorf("the release list does not decode: %w", err)
		}

		all = append(all, got...)

		if len(got) < perPage {
			return all, nil
		}
	}

	return nil, fmt.Errorf("the repository lists more than %d releases", perPage*maxPages)
}

// download reads an asset's bytes, refusing more than limit.
func (c ghClient) download(ctx context.Context, a ghAsset, limit int64) ([]byte, error) {
	return c.do(ctx, http.MethodGet, a.URL, "application/octet-stream", "", nil, limit)
}

// upload adds an asset named name to rel.
func (c ghClient) upload(ctx context.Context, rel ghRelease, name string, body []byte) (ghAsset, error) {
	base, _, _ := strings.Cut(rel.UploadURL, "{")
	if base == "" {
		return ghAsset{}, fmt.Errorf("release %s has no upload address", rel.TagName)
	}

	target := base + "?name=" + url.QueryEscape(name)

	b, err := c.do(ctx, http.MethodPost, target, "application/vnd.github+json", "application/octet-stream", body, maxAssetAnswer)
	if err != nil {
		return ghAsset{}, err
	}

	var a ghAsset
	if err := json.Unmarshal(b, &a); err != nil {
		return ghAsset{}, fmt.Errorf("the upload answer for %s does not decode: %w", name, err)
	}

	if a.Name != name {
		return ghAsset{}, fmt.Errorf("the upload of %s came back named %q", name, a.Name)
	}

	return a, nil
}

// rename gives an asset a new name.
func (c ghClient) rename(ctx context.Context, a ghAsset, name string) error {
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return fmt.Errorf("encode the rename of %s: %w", a.Name, err)
	}

	_, err = c.do(ctx, http.MethodPatch, a.URL, "application/vnd.github+json", "application/json", body, maxAssetAnswer)

	return err
}

// remove deletes an asset.
func (c ghClient) remove(ctx context.Context, a ghAsset) error {
	_, err := c.do(ctx, http.MethodDelete, a.URL, "application/vnd.github+json", "", nil, maxAssetAnswer)

	return err
}

// assetsByName indexes a release's assets.
func assetsByName(rel ghRelease) map[string]ghAsset {
	out := make(map[string]ghAsset, len(rel.Assets))
	for _, a := range rel.Assets {
		out[a.Name] = a
	}

	return out
}

// releaseLabel names a release in a log line.
func releaseLabel(rel ghRelease) string {
	return rel.TagName + " (release " + strconv.FormatInt(rel.ID, 10) + ")"
}
