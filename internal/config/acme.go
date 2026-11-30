package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrACMEZoneMissing refuses an enabled acme section on a bloc with no
// Cloudflare zone, because the DNS challenge needs a zone to write to.
var ErrACMEZoneMissing = errors.New("acme: enabled needs cloudflare.zone, the zone the DNS challenge writes to")

// ErrACMEDirectoryInvalid refuses an acme.directory that isn't an https
// address with a host and no user part.
var ErrACMEDirectoryInvalid = errors.New("acme: acme.directory must be an https address with a host")

// ACMEConfig is the bloc's acme section. It says that the bloc's managed
// services get publicly trusted certificates from an ACME directory,
// through the DNS challenge in the bloc's Cloudflare zone.
//
// The section holds no zone id on purpose. Populate resolves the id from
// cloudflare.zone through the Cloudflare API and records it in the bloc's
// vault, so nobody types one by hand.
type ACMEConfig struct {
	// Enabled turns the section on. Nil means off, and only an explicit
	// enabled: true opts in.
	Enabled *bool `json:"enabled,omitempty" mapstructure:"enabled" yaml:"enabled,omitempty"`

	// AcceptTerms is the operator's acceptance of the terms of service
	// that the ACME directory names when the bloc is built. The build
	// records the exact terms address, who accepted, and when. Nil means
	// the key is absent, and the build then asks at a terminal.
	AcceptTerms *bool `json:"accept_terms,omitempty" mapstructure:"accept_terms" yaml:"accept_terms,omitempty"`

	// Directory is the ACME directory's address. When it is empty, the
	// managed services use their default directory.
	Directory string `json:"directory,omitempty" mapstructure:"directory" yaml:"directory,omitempty"`
}

// ACMEEnabled reports whether the bloc's acme section is on. Only an
// explicit enabled: true returns true.
func ACMEEnabled(c *ACMEConfig) bool {
	return c != nil && c.Enabled != nil && *c.Enabled
}

// ACMETermsAccepted reports whether the section accepts the directory's
// terms, and whether the key was set at all.
func ACMETermsAccepted(c *ACMEConfig) (accepted, set bool) {
	if c == nil || c.AcceptTerms == nil {
		return false, false
	}

	return *c.AcceptTerms, true
}

// Validate checks the section against the bloc's merged Cloudflare
// settings. A refusal names the key it is about and never its value.
func (c *ACMEConfig) Validate(cloudflare *CloudflareConfig) error {
	if c == nil {
		return nil
	}

	if c.Directory != "" {
		err := validateACMEDirectory(c.Directory)
		if err != nil {
			return err
		}
	}

	if ACMEEnabled(c) && (cloudflare == nil || strings.TrimSpace(cloudflare.Zone) == "") {
		return ErrACMEZoneMissing
	}

	return nil
}

// validateACMEDirectory checks that the directory is an https address
// with a host and no user part.
func validateACMEDirectory(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("%w: it doesn't parse as an address", ErrACMEDirectoryInvalid)
	}

	switch {
	case parsed.Scheme != "https":
		return fmt.Errorf("%w: its scheme isn't https", ErrACMEDirectoryInvalid)
	case parsed.Host == "" || parsed.Hostname() == "":
		return fmt.Errorf("%w: it has no host", ErrACMEDirectoryInvalid)
	case parsed.User != nil:
		return fmt.Errorf("%w: it carries a user part", ErrACMEDirectoryInvalid)
	}

	return nil
}
