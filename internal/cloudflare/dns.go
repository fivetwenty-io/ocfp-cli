package cloudflare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	Proxied bool   `json:"proxied"`
}

// UpsertCNAME creates or updates a proxied CNAME name -> target. A record that
// has the right target and isn't proxied is only proxied, and keeps its other
// fields. Idempotent.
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
		path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

		if existing[0].Content == target {
			if existing[0].Proxied {
				return nil
			}

			err := c.do(ctx, http.MethodPatch, path, map[string]any{"proxied": true}, nil)
			if err != nil {
				return fmt.Errorf("proxy dns %q: %w", name, err)
			}

			return nil
		}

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
// bastion rebuild propagates within a minute). A record that has the right
// address and is proxied is only unproxied, and keeps its other fields.
// Idempotent.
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
		path := "/zones/" + zoneID + "/dns_records/" + existing[0].ID

		if existing[0].Content == ip {
			if !existing[0].Proxied {
				return nil
			}

			err := c.do(ctx, http.MethodPatch, path, map[string]any{"proxied": false}, nil)
			if err != nil {
				return fmt.Errorf("unproxy dns %q: %w", name, err)
			}

			return nil
		}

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

// Codes of the edit probe that a pasted token runs.
const (
	// CodeProbeExists refuses to probe because a record by the probe's
	// name is already in the zone, which ocfp never touches.
	CodeProbeExists = "DNS_CHALLENGE_PROBE_EXISTS"
	// CodeEditRefused reports that the token couldn't write a TXT record
	// in the zone, so it can't answer a DNS challenge.
	CodeEditRefused = "DNS_CHALLENGE_EDIT_REFUSED"
	// CodeProbeLeft reports that the probe record was written but not
	// removed. The refusal names its id, so the operator can remove it.
	CodeProbeLeft = "DNS_CHALLENGE_PROBE_LEFT"
)

// probeLabel is the first label of the probe record's name.
const probeLabel = "_ocfp-dns-check"

// probeTTL is the probe record's time to live, in seconds.
const probeTTL = 60

// ProbeName returns the name of the probe record in zone.
func ProbeName(zone string) string {
	return probeLabel + "." + strings.TrimSuffix(strings.TrimSpace(zone), ".")
}

// ProbeZoneEdit proves that the client's token can edit the zone's DNS
// records. It writes one TXT record named ProbeName(zone) with a random
// value, and then deletes it by its id on every path, including a failed
// write. When a record by that name is already in the zone, it touches
// nothing and refuses with CodeProbeExists, naming the records' ids. A
// probe record that couldn't be deleted is refused with CodeProbeLeft,
// naming its id, and that code comes first when the write failed too,
// because the operator must act on it. No refusal ever holds the token.
func (c *Client) ProbeZoneEdit(ctx context.Context, zoneID, zone string) error {
	if !plainZoneID(zoneID) {
		return &TokenError{Code: CodeZoneInvalid, Detail: "the zone id is empty or not a plain identifier"}
	}

	if strings.Trim(strings.TrimSpace(zone), ".") == "" {
		return &TokenError{Code: CodeZoneInvalid, Detail: "the zone name is empty"}
	}

	name := ProbeName(zone)

	existing, err := c.listTXT(ctx, zoneID, name)
	if err != nil {
		return &TokenError{Code: CodeRecordsRefused, Detail: "listing the probe record " + name + " failed (" + c.scrub(err.Error()) + ")"}
	}

	if len(existing) > 0 {
		ids := make([]string, 0, len(existing))
		for _, r := range existing {
			ids = append(ids, r.ID)
		}

		return &TokenError{
			Code: CodeProbeExists,
			Detail: "the zone already holds " + name + " (record id " + strings.Join(ids, ", ") +
				"), and ocfp never touches a record it didn't write; remove it and run populate again",
		}
	}

	value, err := probeValue()
	if err != nil {
		return err
	}

	var made dnsRecord

	createErr := c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", map[string]any{
		"type": "TXT", "name": name, "content": value, "ttl": probeTTL,
	}, &made)

	ids, findErr := c.probeIDs(ctx, zoneID, name, value, made.ID)

	cleanupErr := c.deleteProbe(ctx, zoneID, name, ids, findErr)

	if createErr != nil {
		refusal := &TokenError{
			Code:   CodeEditRefused,
			Detail: "the token couldn't write a TXT record in the zone (" + c.scrub(createErr.Error()) + "); it needs DNS edit on the zone",
		}

		if cleanupErr != nil {
			return errors.Join(cleanupErr, refusal)
		}

		return refusal
	}

	return cleanupErr
}

// probeIDs returns the ids of the probe records to delete: the id the
// write returned, or else every record that holds the probe's value.
func (c *Client) probeIDs(ctx context.Context, zoneID, name, value, madeID string) ([]string, error) {
	if madeID != "" {
		return []string{madeID}, nil
	}

	found, err := c.listTXT(ctx, zoneID, name)
	if err != nil {
		return nil, err
	}

	var ids []string

	for _, r := range found {
		if strings.Trim(r.Content, `"`) == value {
			ids = append(ids, r.ID)
		}
	}

	return ids, nil
}

// deleteProbe deletes each probe record by its id. A record that is
// already gone counts as deleted.
func (c *Client) deleteProbe(ctx context.Context, zoneID, name string, ids []string, findErr error) error {
	if findErr != nil {
		return &TokenError{
			Code: CodeProbeLeft,
			Detail: "ocfp couldn't tell whether the probe record " + name + " was written (" + c.scrub(findErr.Error()) +
				"); check the zone for it and remove it",
		}
	}

	var left []string

	for _, id := range ids {
		if !plainZoneID(id) {
			left = append(left, id)

			continue
		}

		err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+id, nil, nil)
		if err != nil && !errors.Is(err, ErrNotFound) {
			left = append(left, id)
		}
	}

	if len(left) > 0 {
		return &TokenError{
			Code:   CodeProbeLeft,
			Detail: "the probe record " + name + " (record id " + strings.Join(left, ", ") + ") couldn't be removed; remove it in the dashboard",
		}
	}

	return nil
}

// listTXT lists the zone's TXT records named name.
func (c *Client) listTXT(ctx context.Context, zoneID, name string) ([]dnsRecord, error) {
	q := url.Values{}
	q.Set("type", "TXT")
	q.Set("name", name)

	var records []dnsRecord

	err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?"+q.Encode(), nil, &records)

	return records, err
}

// probeValue returns a random value for the probe record.
func probeValue() (string, error) {
	b := make([]byte, 16)

	_, err := rand.Read(b)
	if err != nil {
		return "", fmt.Errorf("making the probe record's value: %w", err)
	}

	return "ocfp-dns-check-" + hex.EncodeToString(b), nil
}
