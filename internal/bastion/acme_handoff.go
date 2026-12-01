package bastion

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// Refusal codes of the deployment CA's lookup.
const (
	// CodeDeploymentCANotFound reports that no deployment's exodus data
	// names the managing system's address beside a deployment CA.
	CodeDeploymentCANotFound = "FIRST_RUN_DEPLOYMENT_CA_NOT_FOUND"
	// CodeDeploymentCAAmbiguous reports that several deployments' exodus
	// data name the managing system's address beside a deployment CA.
	CodeDeploymentCAAmbiguous = "FIRST_RUN_DEPLOYMENT_CA_AMBIGUOUS"
)

// The exodus keys the lookup reads.
const (
	// exodusKeyURL is the managing system's public address.
	exodusKeyURL = "url"
	// ExodusKeyDeploymentCA is the certificate of the deployment's own CA,
	// which signs the certificate the managing system serves until its
	// public one arrives.
	ExodusKeyDeploymentCA = "deployment_ca_certificate"
)

// exodusRoot is where Genesis keeps every deployment's exodus data, as
// exodusRoot/<env>/<kit>.
const exodusRoot = vault.SecretPrefix + "/exodus"

// exodusVault is the part of the vault the lookup needs. Safe implements
// it.
type exodusVault interface {
	GetAll(path string) (map[string]interface{}, error)
	List(path string) ([]string, error)
}

// DeploymentCA finds the deployment whose exodus data names address's
// origin as its url and holds a deployment CA, and returns that CA's PEM
// text. It refuses with CodeDeploymentCANotFound when no deployment
// matches and CodeDeploymentCAAmbiguous when several do. Refusals name
// exodus paths and keys, never their values.
func DeploymentCA(store vault.FirstRunVault, address string) (string, error) {
	want, ok := originOf(address)
	if !ok {
		return "", &firstrun.Error{Code: firstrunready.CodeAddressInvalid, Detail: "the managing system's address is not an https address with a host"}
	}

	exodus, ok := store.(exodusVault)
	if !ok {
		return "", &firstrun.Error{
			Code:   CodeDeploymentCANotFound,
			Detail: "the bloc's vault can't list " + exodusRoot + "/, so the deployment CA can't be found",
		}
	}

	leaves, err := exodusLeaves(exodus)
	if err != nil {
		return "", err
	}

	var (
		matches []string
		caPEM   string
	)

	for _, leafPath := range leaves {
		leaf, err := exodus.GetAll(leafPath)
		if errors.Is(err, vault.ErrSecretNotFound) {
			continue
		}

		if err != nil {
			return "", fmt.Errorf("reading the exodus data at %s: %w", leafPath, err)
		}

		raw, _ := leaf[exodusKeyURL].(string)
		if got, ok := originOf(raw); !ok || got != want {
			continue
		}

		ca, _ := leaf[ExodusKeyDeploymentCA].(string)
		if strings.TrimSpace(ca) == "" {
			continue
		}

		if !holdsCertificate(ca) {
			return "", &firstrun.Error{
				Code:   firstrunready.CodeCAInvalid,
				Detail: fmt.Sprintf("the exodus key %s at %s holds no certificate", ExodusKeyDeploymentCA, leafPath),
			}
		}

		matches = append(matches, leafPath)
		caPEM = ca
	}

	switch len(matches) {
	case 0:
		return "", &firstrun.Error{
			Code: CodeDeploymentCANotFound,
			Detail: fmt.Sprintf("no exodus data under %s/ names the managing system's address beside %s; "+
				"deploy the managing system first, or name its CA with --ca", exodusRoot, ExodusKeyDeploymentCA),
		}
	case 1:
		return caPEM, nil
	default:
		return "", &firstrun.Error{
			Code: CodeDeploymentCAAmbiguous,
			Detail: fmt.Sprintf("the exodus data at %s all name the managing system's address beside %s; "+
				"name its CA with --ca", strings.Join(matches, ", "), ExodusKeyDeploymentCA),
		}
	}
}

// exodusLeaves lists every exodusRoot/<env>/<kit> leaf, in order.
func exodusLeaves(store exodusVault) ([]string, error) {
	envs, err := store.List(exodusRoot)
	if errors.Is(err, vault.ErrSecretNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("listing %s/: %w", exodusRoot, err)
	}

	var leaves []string

	for _, env := range envs {
		env = strings.TrimSuffix(env, "/")
		if !plainSegment(env) {
			continue
		}

		envPath := exodusRoot + "/" + env

		kits, err := store.List(envPath)
		if errors.Is(err, vault.ErrSecretNotFound) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("listing %s/: %w", envPath, err)
		}

		for _, kit := range kits {
			if strings.HasSuffix(kit, "/") || !plainSegment(kit) {
				continue
			}

			leaves = append(leaves, envPath+"/"+kit)
		}
	}

	sort.Strings(leaves)

	return leaves, nil
}

// plainSegment reports whether s is one non-empty vault path segment.
func plainSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\") &&
		strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f }) < 0
}

// originOf gives raw's https origin with its host in lower case and the
// default port dropped, or false when raw isn't an https address with a
// host.
func originOf(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return "", false
	}

	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" || parsed.User != nil {
		return "", false
	}

	host := strings.ToLower(parsed.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	if port := parsed.Port(); port != "" && port != "443" {
		host += ":" + port
	}

	return "https://" + host, true
}

// holdsCertificate reports whether text holds at least one PEM
// certificate that parses.
func holdsCertificate(text string) bool {
	rest := []byte(text)

	for {
		var block *pem.Block

		block, rest = pem.Decode(rest)
		if block == nil {
			return false
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		_, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			return true
		}
	}
}
