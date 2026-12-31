package vaultunseal

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// stateDir and caName place the kept CA certificate: under ocfp's state home,
// in the directory that the vault verbs keep the env's state in.
const (
	stateDir = "vault"
	caName   = "ca.pem"
)

// ErrOtherCA is returned for a CA that is not the kept one.
var ErrOtherCA = errors.New("this host keeps another CA certificate for this vault")

// ManifestNodes returns the address of each node of the instance group named
// group, from the manifest that Genesis keeps of an env's last deploy. That
// file is on the bastion, so it can be read while the vault is sealed.
func ManifestNodes(path, group string) ([]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the env's own manifest in its repository
	if err != nil {
		return nil, fmt.Errorf("read the manifest of the last deploy: %w", err)
	}

	var m struct {
		InstanceGroups []struct {
			Name     string `yaml:"name"`
			Networks []struct {
				StaticIPs []string `yaml:"static_ips"`
			} `yaml:"networks"`
		} `yaml:"instance_groups"`
	}

	// The parser's own error quotes the file, so it is not passed on.
	if yaml.Unmarshal(b, &m) != nil {
		return nil, fmt.Errorf("the manifest at %s cannot be parsed", path)
	}

	for _, g := range m.InstanceGroups {
		if g.Name != group || len(g.Networks) == 0 {
			continue
		}

		var nodes []string

		for _, ip := range g.Networks[0].StaticIPs {
			if net.ParseIP(ip) == nil {
				return nil, fmt.Errorf("the manifest at %s names a node that is not an IP address", path)
			}

			nodes = append(nodes, net.JoinHostPort(ip, APIPort))
		}

		if len(nodes) > 0 {
			return nodes, nil
		}
	}

	return nil, fmt.Errorf("the manifest at %s names no address for the %s nodes", path, group)
}

// caPath is where the CA certificate of env's vault is kept.
func caPath(stateHome, env string) string { return filepath.Join(stateHome, stateDir, env, caName) }

// KeptCA returns the CA certificate that KeepCA kept for env's vault.
func KeptCA(stateHome, env string) ([]byte, error) {
	b, err := os.ReadFile(caPath(stateHome, env))
	if err != nil {
		return nil, fmt.Errorf("read the kept CA certificate: %w", err)
	}

	return b, nil
}

// KeepCA keeps the CA certificate of env's vault on this host. The vault
// itself holds it, and a sealed vault can't be read, so without this copy
// nobody could check that a node is the vault's before giving it a key. Only
// the certificates in caPEM are kept, and they are public. One that has
// expired is never kept.
//
// It never replaces another CA. The kept one is what tells an impostor from
// the vault, and the new one can come from that impostor.
func KeepCA(stateHome, env string, caPEM []byte) error { return keepCA(stateHome, env, caPEM, false) }

// ReplaceCA is KeepCA for a CA that a person named, which replaces the kept
// one.
func ReplaceCA(stateHome, env string, caPEM []byte) error { return keepCA(stateHome, env, caPEM, true) }

func keepCA(stateHome, env string, caPEM []byte, replace bool) error {
	certs, err := CurrentCAs(caPEM)
	if err != nil {
		return err
	}

	path := caPath(stateHome, env)

	have, err := os.ReadFile(path) //nolint:gosec // ocfp's own state file
	if err == nil && bytes.Equal(have, certs) {
		return nil
	}

	if !replace && err == nil {
		return ErrOtherCA
	}

	if !replace && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read the kept CA certificate: %w", err)
	}

	err = writeState(path, certs)
	if err != nil {
		return fmt.Errorf("keep the vault's CA certificate: %w", err)
	}

	return nil
}

// writeState writes the state file at path whole or not at all, by a rename
// within its directory.
func writeState(path string, data []byte) error {
	writeguard.Check("vault state write", path)

	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return fmt.Errorf("make the state directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("write a new copy: %w", err)
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("write a new copy: %w", err)
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return fmt.Errorf("put the new copy in place: %w", err)
	}

	return syncDir(dir)
}
