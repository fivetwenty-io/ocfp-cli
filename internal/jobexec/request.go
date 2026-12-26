// Package jobexec runs jobs on a bastion for the instance that owns the bloc.
// It accepts a job only when the request is signed by the owner key that the
// bastion's owner record names.
package jobexec

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobrequest"
	"github.com/fivetwenty-io/ocfp-cli/internal/strictjson"
)

// The request format is package jobrequest's, which a requester can import
// without what running a job takes. These names mean the same here.
type (
	// Request is the payload of a job request.
	Request = jobrequest.Request

	// SignedRequest is the signed form of a job request as it is sent.
	SignedRequest = jobrequest.SignedRequest
)

// The format, the signing context, and the actions of a job request.
const (
	RequestFormatV1       = jobrequest.RequestFormatV1
	RequestSigningContext = jobrequest.RequestSigningContext
	ActionRun             = jobrequest.ActionRun
	ActionCancel          = jobrequest.ActionCancel
	ActionAttach          = jobrequest.ActionAttach
	ActionWireContract    = jobrequest.ActionWireContract
)

// RequestSigningBytes returns the message that is signed for payload.
func RequestSigningBytes(payload []byte) []byte {
	return jobrequest.RequestSigningBytes(payload)
}

// decodeRequest decodes a job request payload with strictjson, which refuses
// anything that two JSON readers could read differently, and then refuses a
// string that holds U+FFFD, which checkStrings explains. It returns the
// top-level keys that name no field, so the caller can refuse them once it
// has checked the wire contract.
func decodeRequest(payload []byte) (Request, []string, error) {
	var req Request

	unknown, err := strictjson.DecodeWithUnknown(payload, &req)
	if err != nil {
		return Request{}, nil, err
	}

	err = checkStrings(req)
	if err != nil {
		return Request{}, nil, err
	}

	return req, unknown, nil
}

// checkStrings refuses a request whose strings hold U+FFFD, which the
// standard decoder writes in place of an escape that names no character. The
// decoded text cannot tell that character from a U+FFFD the requester wrote,
// so a request that really means U+FFFD is refused as well, on purpose. The
// fields are checked in a fixed order, and env in key order, so the message
// always names the same field.
func checkStrings(r Request) error {
	for _, f := range []struct{ name, value string }{
		{"job id", r.JobID},
		{"verb", r.Verb},
		{"installation id", r.InstallationID},
		{"instance id", r.InstanceID},
		{"org", r.Org},
		{"bloc", r.Bloc},
	} {
		if strings.ContainsRune(f.value, utf8.RuneError) {
			return fmt.Errorf("%s holds U+FFFD", f.name)
		}
	}

	for _, k := range slices.Sorted(maps.Keys(r.Env)) {
		if strings.ContainsRune(k, utf8.RuneError) || strings.ContainsRune(r.Env[k], utf8.RuneError) {
			return fmt.Errorf("env %s holds U+FFFD", quote(k))
		}
	}

	return nil
}

// maxQuoted bounds how many bytes of request text a message quotes.
const maxQuoted = 80

// quote returns s quoted with %+q, which escapes every byte outside printable
// ASCII, cut at maxQuoted bytes on a rune boundary, so that text from a
// request never reaches a message unescaped or unbounded.
func quote(s string) string {
	if len(s) <= maxQuoted {
		return fmt.Sprintf("%+q", s)
	}

	cut := maxQuoted
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return fmt.Sprintf("%+q...", s[:cut])
}
