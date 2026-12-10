package vault

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// ErrFQDNBaseConflict is returned when the vault already holds the bloc's
// fqdns under a base other than the one asked for.
var ErrFQDNBaseConflict = errors.New("the vault already holds fqdns from a different base")

// PopulateFQDNsFromBase records base as the bloc config's fqdns.base and
// populates the fqdns phase from it, writing its report to w. It adds only
// the keys the vault lacks, and it refuses when the vault already holds fqdns
// under another base, unless opts.Force says to overwrite them. A dry run
// reads the vault and prints the plan, and it changes neither the vault nor
// the config file.
func (m *Manager) PopulateFQDNsFromBase(base string, opts *PopulateOptions, w io.Writer) error {
	err := config.ValidateFQDNBase(base)
	if err != nil {
		return fmt.Errorf("invalid populate flags: %w", err)
	}

	err = opts.fqdnFilter().ValidateScope(PhaseFQDNs)
	if err != nil {
		return err
	}

	err = m.client.ValidateConnection()
	if err != nil {
		return fmt.Errorf("vault connection validation failed: %w", err)
	}

	return m.populateFQDNsFromBase(base, opts, w)
}

// populateFQDNsFromBase is PopulateFQDNsFromBase once the vault connection
// has been checked.
func (m *Manager) populateFQDNsFromBase(base string, opts *PopulateOptions, w io.Writer) error {
	err := config.ValidateFQDNBase(base)
	if err != nil {
		return err
	}

	if !opts.Force {
		err = m.checkHeldFQDNBase(base)
		if err != nil {
			return err
		}
	}

	run := *opts
	run.Subcommand = PhaseFQDNs

	if run.DryRun {
		if m.config.FQDNs == nil {
			m.config.FQDNs = &config.FQDNConfig{} //nolint:exhaustruct // only the base is known
		}

		m.config.FQDNs.Base = base

		target := ""
		if m.client != nil {
			target = m.client.GetClient().Address()
		}

		return m.populateDryRun(&run, m.safe, target, w)
	}

	err = config.SetFQDNBase(m.config, base)
	if err != nil {
		return fmt.Errorf("record fqdns.base in the bloc config: %w", err)
	}

	return m.populateFQDNsPhase(&run, w)
}

// checkHeldFQDNBase refuses when a plane's fqdns record names a base other
// than base.
func (m *Manager) checkHeldFQDNBase(base string) error {
	pb := NewPathBuilder(m.config, m.blocName)

	for _, plane := range fqdnPlanes {
		path := pb.GetFQDNsPath(plane)

		record, err := m.safe.GetAll(path)
		if err != nil {
			if errors.Is(err, ErrSecretNotFound) {
				continue
			}

			return fmt.Errorf("failed to read FQDN record at %s: %w", path, err)
		}

		held := heldFQDNBase(record)
		if held != "" && held != base {
			return fmt.Errorf("%w: the %s plane's fqdns at %s are under %s, and %s was asked for; "+
				"change a base in place with ocfp vault populate fqdns --base %s --force",
				ErrFQDNBaseConflict, plane, path, held, base, base)
		}
	}

	return nil
}

// heldFQDNBase is the base a plane's fqdns record names. The record's own
// base key says it. A record without that key still gives the base away in
// the apps and system names, which sit directly under it.
func heldFQDNBase(record map[string]any) string {
	if b := strings.TrimSpace(valueString(record["base"])); b != "" {
		return b
	}

	for _, host := range []string{"apps", "system"} {
		if v := strings.TrimSpace(valueString(record[host])); strings.HasPrefix(v, host+".") {
			return strings.TrimPrefix(v, host+".")
		}
	}

	return ""
}
