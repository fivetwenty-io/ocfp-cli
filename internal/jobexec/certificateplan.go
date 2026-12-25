package jobexec

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// The bounds of a request's list of certificates.
const (
	certificatesMax    = 50
	certificatePathMax = 256
)

// typeX509 is the type that genesis lists a certificate under.
const typeX509 = "x509"

var (
	// certificatePath is a path of a secret under its deployment's own. It
	// holds no character that genesis reads as a filter, and it can't be
	// taken for an option.
	certificatePath = regexp.MustCompile(`\A[A-Za-z0-9_][A-Za-z0-9_.-]*(/[A-Za-z0-9_][A-Za-z0-9_.-]*)*\z`)

	// certificateKind is how genesis describes a certificate in its list of
	// secrets, whether it is a CA, and what signs it.
	certificateKind = regexp.MustCompile(`\AX\.509 certificate - (CA, )?(?:(?:explicitly )?self-signed|signed by '([^']+)')\z`)
)

// certificatePaths reads a request's list of paths. It refuses a list that
// names nothing, because genesis takes no path to mean every secret, and
// one with any entry that isn't a plain path. The refusal gives the place of
// an entry and never the entry.
func certificatePaths(list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, certFail(codeCertsRequest, "the request names no certificate, and genesis would then act on every secret of the deployment")
	}

	paths := strings.Split(list, ",")
	if len(paths) > certificatesMax {
		return nil, certFail(codeCertsRequest, "the request names more than %d certificates", certificatesMax)
	}

	for i, p := range paths {
		switch {
		case strings.TrimSpace(p) == "":
			return nil, certFail(codeCertsRequest, "entry %d of the list is blank", i+1)
		case len(p) > certificatePathMax || !certificatePath.MatchString(p):
			return nil, certFail(codeCertsRequest, "entry %d of the list isn't the whole path of a certificate", i+1)
		case slices.Contains(paths[:i], p):
			return nil, certFail(codeCertsRequest, "entry %d of the list is there twice", i+1)
		}
	}

	return paths, nil
}

// plannedSecret is a secret that a deployment's kit or manifest defines. For
// a certificate, known is set when genesis said what signs it, and signer is
// empty when it signs itself.
type plannedSecret struct {
	x509, ca, known bool
	signer          string
}

// certificatePlan is every secret that a deployment defines, by its path
// under base, which is where the deployment keeps its own in the vault.
type certificatePlan struct {
	base    string
	secrets map[string]plannedSecret
}

// plan has genesis list the secrets that the deployment defines. The list
// gives no value.
func (c certificateWork) plan(ctx context.Context, j Job, bin string, target genesisTarget) (certificatePlan, error) {
	var stdout boundedOutput

	defer stdout.wipe()

	exit, err := c.genesisQuiet(ctx, j, bin, target, []string{"secrets", "-v", "--json"}, &stdout)
	if err != nil {
		return certificatePlan{}, err
	}

	if exit != 0 {
		return certificatePlan{}, certFail(codeCertsPlan, "genesis exited %d while it listed the deployment's secrets, and its output is held back because it can quote one", exit)
	}

	stdout.mu.Lock()
	defer stdout.mu.Unlock()

	return readCertificatePlan(stdout.buf, "secret/"+strings.ReplaceAll(target.name, "-", "/")+"/"+deploymentType(target.dir)+"/")
}

// readCertificatePlan reads genesis's list. Every path in it has to be under
// base. A deployment that keeps its secrets elsewhere could share them with
// another, so nothing of it is changed here.
func readCertificatePlan(list []byte, base string) (certificatePlan, error) {
	var entries []struct {
		Path        string `json:"path"`
		Type        string `json:"type"`
		Description string `json:"description"`
	}

	err := json.Unmarshal(list, &entries)
	if err != nil || len(entries) == 0 {
		return certificatePlan{}, certFail(codeCertsPlan, "genesis's list of the deployment's secrets can't be read, or it is empty")
	}

	plan := certificatePlan{base: base, secrets: make(map[string]plannedSecret, len(entries))}

	for _, e := range entries {
		path, under := strings.CutPrefix(e.Path, "/"+base)
		if !under {
			return certificatePlan{}, certFail(codeCertsPlan, "the deployment keeps a secret outside %s, so this run can't tell which secrets are its own", base)
		}

		if _, twice := plan.secrets[path]; twice {
			return certificatePlan{}, certFail(codeCertsPlan, "genesis lists one secret of the deployment twice")
		}

		s := plannedSecret{x509: e.Type == typeX509}

		if kind := certificateKind.FindStringSubmatch(e.Description); s.x509 && kind != nil {
			s.known, s.ca, s.signer = true, kind[1] != "", kind[2]
		}

		plan.secrets[path] = s
	}

	return plan, nil
}

// signers returns the path of the CA that signs each of paths, under the
// plan's base. It refuses them all when any one isn't a certificate of the
// deployment, is a CA, or is signed by something that isn't a CA of the
// deployment's own.
func (p certificatePlan) signers(paths []string) (map[string]string, error) {
	out := make(map[string]string, len(paths))

	for i, path := range paths {
		s, planned := p.secrets[path]

		switch {
		case !planned:
			return nil, certFail(codeCertsRefused, "entry %d of the list isn't the path of a secret that this deployment defines", i+1)
		case !s.x509 || !s.known:
			return nil, certFail(codeCertsRefused, "%s isn't a certificate that genesis can sign", path)
		case s.ca:
			return nil, certFail(codeCertsRefused, "%s is a CA, and this job never changes one", path)
		case s.signer == "":
			return nil, certFail(codeCertsRefused, "%s signs itself, so no CA of the deployment can sign it", path)
		}

		ca, own := p.secrets[s.signer]
		if !own || !ca.x509 || !ca.ca {
			return nil, certFail(codeCertsRefused, "%s is signed by a CA that isn't one of this deployment's own secrets, and signing would change that CA's secret", path)
		}

		out[path] = s.signer
	}

	return out, nil
}
