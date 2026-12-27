package bastion

import (
	"fmt"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	ocfpversion "github.com/fivetwenty-io/ocfp-cli/internal/version"
)

// sayWhichOCFPPopulated tells the operator when another version of ocfp
// than the one running init ran vault populate on the bastion, because that
// one writes only what it knows and says nothing of the rest. It also tells
// them when the bastion had no ocfp, so that populate was skipped. out is
// what the populate script printed.
func (m *Manager) sayWhichOCFPPopulated(out string) {
	ran, ok := provision.ParsePopulateOCFP(out)
	own := ocfpversion.Get().Version

	if ok && ran.Missing {
		m.log.Warnw("Skipped vault populate, because the bastion has no ocfp")
		m.progressf("The bastion has no ocfp, so init skipped vault populate, and vault may lack what it writes. %s, and then run 'ocfp vault populate --bloc %s' on the bastion.\n",
			m.installOCFPAdvice(), m.config.Name)

		return
	}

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

// sayUncheckedRepos tells the operator when init left deployment directories
// without a git repository, because the bastion had no ocfp that could check
// their files for secrets. out is what the script printed.
func (m *Manager) sayUncheckedRepos(out string) {
	repos, ok := provision.ParseUncheckedRepos(out)
	if !ok {
		return
	}

	why, advice := "the bastion's ocfp couldn't check their files for secrets", m.newerOCFPAdvice(repos.InHome)
	if repos.NoOCFP {
		why, advice = "the bastion has no ocfp to check their files for secrets", m.installOCFPAdvice()
	}

	if m.tellOnce("Some deployment directories on the bastion aren't git repositories, so the environment file editor can't save files in them. "+
		"Init left them as they are, because %s. %s, and then run init again.", why, advice) {
		m.log.Warnw("Some deployment directories aren't git repositories, because no ocfp on the bastion could check their files",
			"ocfp_found", !repos.NoOCFP)
	}
}

// newerOCFPAdvice says how the bastion gets another ocfp than the one a
// script just ran. The sentence is left open for what to do after it.
func (m *Manager) newerOCFPAdvice(inHome bool) string {
	if inHome {
		return "That ocfp is a copy in the login's home directory, which init finds before the installed one. Move the copy away"
	}

	spec, err := m.ocfpCLIInstallSpec()
	if err == nil && spec.Source == ocfpCLISourceRelease && spec.Version != "" && spec.Version != ocfpversion.Get().Version {
		pin, err := normalizeOCFPCLIVersion(m.config.Bastion.OCFPCLI.Version)
		if err == nil && pin == spec.Version {
			return "bastion.ocfpCli.version pins " + pin + ", so change it or leave it unset, run " + m.ocfpAgain()
		}
	}

	return m.installOCFPAdvice()
}

// installOCFPAdvice says how the bastion gets the ocfp that the bloc's
// settings choose. The sentence is left open too. Init settled the same
// install before any script ran, so a setting it can't read has already
// stopped it.
func (m *Manager) installOCFPAdvice() string {
	spec, err := m.ocfpCLIInstallSpec()
	if err == nil && spec.Source == ocfpCLISourceRelease && spec.Version == "" {
		return "Run " + m.ocfpAgain() + " to install the latest release"
	}

	return "Run " + m.ocfpAgain()
}
