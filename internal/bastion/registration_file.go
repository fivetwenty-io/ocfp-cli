package bastion

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/writeguard"
)

const (
	// RegistrationFile is the name of the bloc registration file the
	// bastion host key phase writes in the bloc's directory under the
	// workstation's data directory, beside the enrollment address record.
	RegistrationFile = "registration.json"
	// RegistrationFormat names the registration file's format. A bloc
	// registration form that reads the file checks it first.
	RegistrationFormat = "ocfp-bloc-registration-v1"
)

// sha256Fingerprint is the shape of a host key fingerprint as
// gossh.FingerprintSHA256 and ssh-keygen print it.
var sha256Fingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

var errNoDataHome = errors.New("no data directory is known")

var errNotAFingerprint = errors.New("the host key is not a SHA256 fingerprint")

// registration is the registration file's content. None of its members is
// a secret: the bloc's name, its provider, and the public fingerprint of
// the bastion's ed25519 host key.
type registration struct {
	Format         string `json:"format"`
	Bloc           string `json:"bloc"`
	Provider       string `json:"provider"`
	BastionHostKey string `json:"bastionHostKey"`
}

// writeRegistrationFile writes the bloc registration file for bloc under
// dataHome and returns its path. The bloc registration form reads the
// file to fill in the bloc's name, its provider, and its bastion's host
// key, so the bastion's worker is approved against a key already on
// record. The write replaces any older file in one rename, so a reader
// never sees half of one.
func writeRegistrationFile(dataHome, bloc, provider, fingerprint string) (string, error) {
	if dataHome == "" {
		return "", fmt.Errorf("writing the bloc registration file: %w", errNoDataHome)
	}

	if !enroll.ValidBloc(bloc) {
		return "", fmt.Errorf("writing the bloc registration file: invalid bloc name %q", bloc)
	}

	if !sha256Fingerprint.MatchString(fingerprint) {
		return "", fmt.Errorf("writing the bloc registration file: %w", errNotAFingerprint)
	}

	data, err := json.MarshalIndent(registration{
		Format:         RegistrationFormat,
		Bloc:           bloc,
		Provider:       provider,
		BastionHostKey: fingerprint,
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("writing the bloc registration file: %w", err)
	}

	dir := filepath.Join(dataHome, bloc)
	writeguard.Check("bloc registration file", dir)

	err = os.MkdirAll(dir, 0o700)
	if err != nil {
		return "", fmt.Errorf("writing the bloc registration file: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+RegistrationFile+".*")
	if err != nil {
		return "", fmt.Errorf("writing the bloc registration file: %w", err)
	}

	name := tmp.Name()

	_, werr := tmp.Write(append(data, '\n'))
	cerr := tmp.Close()

	err = errors.Join(werr, cerr)
	if err != nil {
		_ = os.Remove(name)

		return "", fmt.Errorf("writing the bloc registration file: %w", err)
	}

	path := filepath.Join(dir, RegistrationFile)

	err = os.Rename(name, path)
	if err != nil {
		_ = os.Remove(name)

		return "", fmt.Errorf("writing the bloc registration file: %w", err)
	}

	return path, nil
}

// keepRegistrationFile writes the bloc registration file after the host
// key is recorded and says where it is. A file that can't be written
// leaves the recorded key standing, since the registration form also
// takes the fingerprint the worker step prints.
func (m *Manager) keepRegistrationFile(fingerprint string) {
	path, err := writeRegistrationFile(m.sources().dataHome, m.config.Name, m.config.Provider, fingerprint)
	if err != nil {
		m.log.Warnw("The bloc registration file was not written", "bloc", m.config.Name, "error", err)
		m.progressf("The bloc registration file was not written (%v). "+
			"The bloc registration form also takes the host key fingerprint that the worker step prints.\n", err)

		return
	}

	m.progressf("Wrote the bloc registration file %s. Choose it in the bloc registration form "+
		"to fill in the bloc name, the provider, and the bastion host key.\n", path)
}
