// Package cafile reads the CA file that a bloc config names for the Proxmox
// VE API, for every part of ocfp that connects to it.
package cafile

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// maxSize bounds the file. A bundle of every public CA is far smaller.
const maxSize = 4 << 20

// ErrUnusable is a CA file that ocfp doesn't use. Its text has the reason and
// the path, and nothing of what the file holds.
var ErrUnusable = errors.New("the file in api_ca_file can't be used")

// Path returns the CA file to check the certificate of Proxmox VE against. It
// is empty when the certificate isn't verified at all, or when no file is set
// and the system's own roots apply.
func Path(verify bool, file string) string {
	if !verify {
		return ""
	}

	return file
}

// Check reports whether file can be used, and why not.
func Check(file string) error {
	_, err := Pool(file)

	return err
}

// Pool returns the certificates of file, which then are the only roots that
// count. An empty file name gives nil, which stands for the system's roots.
// The file is read at each call, so a CA that was replaced counts for the
// next client.
func Pool(file string) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil //nolint:nilnil // a nil pool means the system's roots to crypto/tls
	}

	if !filepath.IsAbs(file) {
		return nil, unusable(file, "its path isn't absolute")
	}

	data, err := read(file)
	if err != nil {
		return nil, err
	}

	if strings.Contains(string(data), "PRIVATE KEY") {
		return nil, unusable(file, "it holds a private key, which doesn't belong there")
	}

	pool, found := x509.NewCertPool(), false

	for {
		var block *pem.Block

		block, data = pem.Decode(data)
		if block == nil {
			break
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, unusable(file, "it holds a certificate that can't be read")
		}

		pool.AddCert(cert)

		found = true
	}

	if !found {
		return nil, unusable(file, "it holds no certificate in PEM form")
	}

	return pool, nil
}

// read returns what file holds, when it is a regular file of a sane size.
func read(file string) ([]byte, error) {
	info, err := os.Stat(file)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, unusable(file, "it doesn't exist")
	case err != nil:
		return nil, unusable(file, "it can't be read")
	case !info.Mode().IsRegular():
		return nil, unusable(file, "it isn't a regular file")
	case info.Size() > maxSize:
		return nil, unusable(file, "it is too large")
	}

	f, err := os.Open(file) //nolint:gosec // the path is the operator's own setting
	if err != nil {
		return nil, unusable(file, "it can't be read")
	}

	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxSize))
	if err != nil {
		return nil, unusable(file, "it can't be read")
	}

	if len(data) == 0 {
		return nil, unusable(file, "it is empty")
	}

	return data, nil
}

// unusableError is an ErrUnusable with its reason and its path.
type unusableError struct{ file, why string }

func (e *unusableError) Error() string {
	return ErrUnusable.Error() + ", because " + e.why + ": " + e.file
}

func (e *unusableError) Unwrap() error { return ErrUnusable }

func unusable(file, why string) error { return &unusableError{file: file, why: why} }

// Reason is why err, from a part of ocfp that uses the file, says that it
// can't be used. It is empty for any other error. The file may have changed
// since, so nobody should check it again to learn the reason.
func Reason(err error) string {
	var u *unusableError
	if errors.As(err, &u) {
		return u.Error()
	}

	return ""
}
