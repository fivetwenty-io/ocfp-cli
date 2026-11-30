package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type dnsRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
}

// UpsertCNAME creates or updates a proxied CNAME name -> target. Idempotent.
func (c *Client) UpsertCNAME(ctx context.Context, zoneID, name, target string) error {
	q := url.Values{}
	q.Set("type", "CNAME")
	q.Set("name", name)
	list := "/zones/" + zoneID + "/dns_records?" + q.Encode()

	var existing []dnsRecord

	err := c.do(ctx, http.MethodGet, list, nil, &existing)
	if err != nil {
		return fmt.Errorf("list dns %q: %w", name, err)
	}

	payload := map[string]any{
		"type": "CNAME", "name": name, "content": target,
		"ttl": 1, "proxied": true,
	}
	if len(existing) > 0 {
		if existing[0].Content == target {
			return nil
		}

		path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

		err := c.do(ctx, http.MethodPut, path, payload, nil)
		if err != nil {
			return fmt.Errorf("update dns %q: %w", name, err)
		}

		return nil
	}

	err = c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", payload, nil)
	if err != nil {
		return fmt.Errorf("create dns %q: %w", name, err)
	}

	return nil
}

// DeleteCNAME removes the CNAME named name if present. Absent = success.
func (c *Client) DeleteCNAME(ctx context.Context, zoneID, name string) error {
	q := url.Values{}
	q.Set("type", "CNAME")
	q.Set("name", name)
	list := "/zones/" + zoneID + "/dns_records?" + q.Encode()

	var existing []dnsRecord

	err := c.do(ctx, http.MethodGet, list, nil, &existing)
	if err != nil {
		return fmt.Errorf("list dns %q: %w", name, err)
	}

	if len(existing) == 0 {
		return nil
	}

	path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

	err = c.do(ctx, http.MethodDelete, path, nil, nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("delete dns %q: %w", name, err)
	}

	return nil
}

// UpsertA creates or updates an unproxied A record name -> ip (TTL 60, so a
// bastion rebuild propagates within a minute). Idempotent.
func (c *Client) UpsertA(ctx context.Context, zoneID, name, ip string) error {
	q := url.Values{}
	q.Set("type", "A")
	q.Set("name", name)
	list := "/zones/" + zoneID + "/dns_records?" + q.Encode()

	var existing []dnsRecord

	err := c.do(ctx, http.MethodGet, list, nil, &existing)
	if err != nil {
		return fmt.Errorf("list dns %q: %w", name, err)
	}

	payload := map[string]any{
		"type": "A", "name": name, "content": ip,
		"ttl": 60, "proxied": false,
	}
	if len(existing) > 0 {
		if existing[0].Content == ip {
			return nil
		}

		path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

		err := c.do(ctx, http.MethodPut, path, payload, nil)
		if err != nil {
			return fmt.Errorf("update dns %q: %w", name, err)
		}

		return nil
	}

	err = c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", payload, nil)
	if err != nil {
		return fmt.Errorf("create dns %q: %w", name, err)
	}

	return nil
}

// DeleteA removes the A record named name if present. Absent = success.
func (c *Client) DeleteA(ctx context.Context, zoneID, name string) error {
	q := url.Values{}
	q.Set("type", "A")
	q.Set("name", name)
	list := "/zones/" + zoneID + "/dns_records?" + q.Encode()

	var existing []dnsRecord

	err := c.do(ctx, http.MethodGet, list, nil, &existing)
	if err != nil {
		return fmt.Errorf("list dns %q: %w", name, err)
	}

	if len(existing) == 0 {
		return nil
	}

	path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

	err = c.do(ctx, http.MethodDelete, path, nil, nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("delete dns %q: %w", name, err)
	}

	return nil
}

// Codes of the zone check.
const (
	// CodeZoneInvalid reports that Cloudflare doesn't know the zone id, so
	// the zone is wrong, not the token.
	CodeZoneInvalid = "DNS_CHALLENGE_ZONE_INVALID"
	// CodeRecordsRefused reports that the DNS challenge token may not read
	// the zone's DNS records, so the token is wrong for the zone.
	CodeRecordsRefused = "DNS_CHALLENGE_RECORDS_REFUSED"
)

// Cloudflare's answers that mean the zone id is wrong.
const (
	// cfInvalidZone is "Invalid zone identifier".
	cfInvalidZone = 9109
	// cfNoRoute is "Could not route to ..., perhaps your object
	// identifier is invalid?".
	cfNoRoute = 7003
)

// CheckZoneRecords lists one DNS record of the zone with the client's
// token. It proves that the token and the zone id agree before anything
// is deployed. A zone id that Cloudflare doesn't know is refused with
// CodeZoneInvalid, and any other failure with CodeRecordsRefused. No
// refusal ever holds the token.
func (c *Client) CheckZoneRecords(ctx context.Context, zoneID string) error {
	if !plainZoneID(zoneID) {
		return &TokenError{Code: CodeZoneInvalid, Detail: "the zone id is empty or not a plain identifier"}
	}

	err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?per_page=1", nil, nil)
	if err == nil {
		return nil
	}

	var apiErr *APIError
	if errors.Is(err, ErrNotFound) ||
		(errors.As(err, &apiErr) && (apiErr.HasCode(cfInvalidZone) || apiErr.HasCode(cfNoRoute))) {
		return &TokenError{
			Code: CodeZoneInvalid,
			Detail: "Cloudflare doesn't know zone id " + zoneID + " (" + c.scrub(err.Error()) + "); " +
				"the zone is wrong, not the token, so check that cloudflare.zone names the zone the token was made for",
		}
	}

	return &TokenError{
		Code: CodeRecordsRefused,
		Detail: "the DNS challenge token couldn't list the DNS records of zone id " + zoneID +
			" (" + c.scrub(err.Error()) + "); the token must have DNS edit on that zone",
	}
}

// scrub removes the client's token from text, in case an answer ever
// echoed it.
func (c *Client) scrub(text string) string {
	if c.token == "" {
		return text
	}

	return strings.ReplaceAll(text, c.token, "[token]")
}

// plainZoneID reports whether id is a non-empty identifier of letters,
// digits, and dashes, so it can't change the request's path.
func plainZoneID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}

	for _, r := range id {
		ok := r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return false
		}
	}

	return true
}
