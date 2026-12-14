package config

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// ErrTeardownKeepInvalid refuses a teardown.keep entry that is neither a
// deployment's name nor a glob pattern over one.
var ErrTeardownKeepInvalid = errors.New("teardown: each teardown.keep entry must be a deployment name or a glob pattern over one")

// teardownKeepChars are the characters a teardown.keep entry may hold:
// those of a deployment's name, and those of a glob pattern.
var teardownKeepChars = regexp.MustCompile(`^[A-Za-z0-9._*?\[\]^-]+$`)

// TeardownConfig is the bloc's teardown section. It names what the
// bastion's teardown verbs leave alone.
type TeardownConfig struct {
	// Keep lists the deployments the teardown keeps, each one by its name
	// or by a glob pattern that path.Match reads, such as a hosted control
	// plane that runs on one of the bloc's directors. The teardown never
	// names a kept deployment a stray and never deletes one, and a kept
	// deployment blocks no verb but those that remove its director, which
	// refuse while it remains, since removing the director would take the
	// deployment with it. An entry that names a deployment an unwind verb
	// removes, or one of the bloc's own directors, keeps nothing.
	Keep []string `json:"keep,omitempty" mapstructure:"keep" yaml:"keep,omitempty"`
}

// Keeps reports whether an entry of the section names dep or matches it.
func (c *TeardownConfig) Keeps(dep string) bool {
	if c == nil || dep == "" {
		return false
	}

	for _, p := range c.Keep {
		ok, err := path.Match(strings.TrimSpace(p), dep)
		if err == nil && ok {
			return true
		}
	}

	return false
}

// Validate refuses an entry that is empty, holds a character no
// deployment's name or glob pattern holds, or is a malformed pattern. A
// refusal names the entry's place in the list.
func (c *TeardownConfig) Validate() error {
	if c == nil {
		return nil
	}

	for i, raw := range c.Keep {
		p := strings.TrimSpace(raw)

		if !teardownKeepChars.MatchString(p) {
			return fmt.Errorf("%w: teardown.keep[%d] is empty or holds a character that no deployment name holds", ErrTeardownKeepInvalid, i)
		}

		_, err := path.Match(p, "")
		if err != nil {
			return fmt.Errorf("%w: teardown.keep[%d] is a malformed glob pattern", ErrTeardownKeepInvalid, i)
		}
	}

	return nil
}
