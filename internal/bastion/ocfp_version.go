package bastion

import (
	"fmt"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	ocfpversion "github.com/fivetwenty-io/ocfp-cli/internal/version"
)

// sayWhichOCFPPopulated tells the operator when another version of ocfp
// than the one running init ran vault populate on the bastion, because that
// one writes only what it knows and says nothing of the rest. out is what
// the populate script printed.
func (m *Manager) sayWhichOCFPPopulated(out string) {
	ran, ok := provision.ParsePopulateOCFP(out)
	own := ocfpversion.Get().Version

	if !ok || ran.Version == own {
		return
	}

	m.log.Warnw("Vault populate ran with another version of ocfp than the one running init",
		"bastion", ran.Version, "init", own)

	first := fmt.Sprintf("The bastion's ocfp is %s, and the one running init is %s.", ran.Version, own)
	knows := ran.Version

	if ran.Version == "" {
		first = fmt.Sprintf("Init couldn't read the version of the bastion's ocfp, and the one running init is %s.", own)
		knows = "that one"
	}

	m.progressf("%s Vault populate ran with the bastion's, so it wrote only what %s knows. %s, and then run 'ocfp vault populate --bloc %s' on the bastion.\n",
		first, knows, m.newerOCFPAdvice(ran.InHome), m.config.Name)
}

// newerOCFPAdvice says how the bastion gets another ocfp than the one a
// script just ran. The sentence is left open for what to do after it.
func (m *Manager) newerOCFPAdvice(inHome bool) string {
	if inHome {
		return "That ocfp is a copy in the login's home directory, which init finds before the installed one. Move the copy away"
	}

	// Init settled the same install before any script ran, so a setting it
	// can't read has already stopped it.
	spec, err := m.ocfpCLIInstallSpec()
	if err != nil || spec.Source != ocfpCLISourceRelease {
		return "Run " + m.ocfpAgain()
	}

	if spec.Version == "" {
		return "Run " + m.ocfpAgain() + " to install the latest release"
	}

	pin, err := normalizeOCFPCLIVersion(m.config.Bastion.OCFPCLI.Version)
	if err == nil && pin == spec.Version && pin != ocfpversion.Get().Version {
		return "bastion.ocfpCli.version pins " + pin + ", so change it or leave it unset, run " + m.ocfpAgain()
	}

	return "Run " + m.ocfpAgain()
}
