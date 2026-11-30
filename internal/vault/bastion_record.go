package vault

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// The bloc's bastion record sits in the bloc's config tree, beside the
// first-run public half, so a deployment's manifest can read the
// bastion's host key fingerprint the same way it reads that half. The
// fingerprint is public, so the leaf holds nothing secret.
const (
	// BastionLeaf is the name of the bastion record's leaf.
	BastionLeaf = "bastion"
	// BastionHostKeyFingerprintKey holds the SHA256 fingerprint of the
	// bastion's ed25519 host key, in the form ssh-keygen -l prints.
	BastionHostKeyFingerprintKey = "host_key_fingerprint"
	// CodeBastionHostKeyFingerprintInvalid refuses a fingerprint that
	// isn't a SHA256 fingerprint, so nothing else reaches the leaf.
	CodeBastionHostKeyFingerprintInvalid = "BASTION_HOST_KEY_FINGERPRINT_INVALID"
)

// hostKeyFingerprintPrefix starts every SHA256 fingerprint.
const hostKeyFingerprintPrefix = "SHA256:"

// base64Alphabet is the standard base64 alphabet, without padding.
const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// BastionRecordPath returns the leaf that records the bloc's bastion:
// secret/config/{bloc}/mgmt/bastion.
func BastionRecordPath(bloc string) string {
	return strings.Join([]string{SecretPrefix, ConfigPrefix, bloc, MgmtEnvType, BastionLeaf}, "/")
}

// CheckHostKeyFingerprint refuses anything but a SHA256 fingerprint: the
// prefix SHA256: and the unpadded standard base64 of a 32-byte digest.
func CheckHostKeyFingerprint(fingerprint string) error {
	digest, ok := strings.CutPrefix(fingerprint, hostKeyFingerprintPrefix)
	// The decoder skips line breaks, so the digest's characters are
	// checked first, and nothing but the alphabet reaches the leaf.
	if ok && strings.Trim(digest, base64Alphabet) == "" {
		raw, err := base64.RawStdEncoding.Strict().DecodeString(digest)
		if err == nil && len(raw) == sha256.Size {
			return nil
		}
	}

	return &firstrun.Error{
		Code:   CodeBastionHostKeyFingerprintInvalid,
		Detail: "the bastion's host key fingerprint is not a SHA256 fingerprint, so nothing was recorded",
	}
}

// BastionRecordOutcome says what RecordBastionHostKeyFingerprint did.
type BastionRecordOutcome struct {
	// Wrote reports that the leaf was written.
	Wrote bool
	// Replaced reports that the leaf held another fingerprint, which the
	// write replaced, as it does after a bastion recycle changes the key.
	Replaced bool
}

// ReadBastionHostKeyFingerprint returns the fingerprint the bloc's
// bastion record holds, or the empty string when it holds none. A value
// that isn't text is reported, because ocfp never writes one.
func ReadBastionHostKeyFingerprint(store FirstRunVault, bloc string) (string, error) {
	err := checkFirstRunArgs(store, bloc)
	if err != nil {
		return "", err
	}

	leaf, err := readLeaf(store, BastionRecordPath(bloc))
	if err != nil {
		return "", err
	}

	fingerprint, ok := leafString(leaf, BastionHostKeyFingerprintKey)
	if !ok {
		return "", &firstrun.Error{
			Code:   CodeBastionHostKeyFingerprintInvalid,
			Detail: "the bloc's recorded bastion host key fingerprint is not text",
		}
	}

	return fingerprint, nil
}

// RecordBastionHostKeyFingerprint writes fingerprint to the bloc's
// bastion record. It writes only when the leaf holds another value, so a
// rerun with the same key writes nothing, and it writes only its own key,
// so any other key on the leaf stays.
func RecordBastionHostKeyFingerprint(store FirstRunVault, bloc, fingerprint string) (BastionRecordOutcome, error) {
	err := checkFirstRunArgs(store, bloc)
	if err != nil {
		return BastionRecordOutcome{}, err
	}

	err = CheckHostKeyFingerprint(fingerprint)
	if err != nil {
		return BastionRecordOutcome{}, err
	}

	leaf, err := readLeaf(store, BastionRecordPath(bloc))
	if err != nil {
		return BastionRecordOutcome{}, err
	}

	current, _ := leafString(leaf, BastionHostKeyFingerprintKey)
	if current == fingerprint {
		return BastionRecordOutcome{}, nil
	}

	_, held := leaf[BastionHostKeyFingerprintKey]

	err = store.SetMultiple(BastionRecordPath(bloc), map[string]interface{}{BastionHostKeyFingerprintKey: fingerprint})
	if err != nil {
		return BastionRecordOutcome{}, fmt.Errorf("writing the bastion's host key fingerprint: %w", err)
	}

	return BastionRecordOutcome{Wrote: true, Replaced: held}, nil
}
