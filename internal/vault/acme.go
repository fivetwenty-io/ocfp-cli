package vault

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// The acme leaf and the DNS challenge token's leaf.
const (
	// ACMELeaf is the name of the leaf, beside the first-run public leaf,
	// that records how the bloc's managed services get their certificate.
	ACMELeaf = "acme"
	// DNSChallengeLeaf is the name of the leaf, in the bloc's operator
	// tree, that holds the DNS challenge token.
	DNSChallengeLeaf = "dns-challenge"
	// DNSChallengeTokenKey is the key that holds the token in its leaf.
	DNSChallengeTokenKey = "token"
)

// The keys of the acme leaf. None of them holds a secret.
const (
	// ACMEKeySource is "acme" while the bloc's acme section is on.
	ACMEKeySource = "source"
	// ACMEKeyProvider names the DNS provider, which is "cloudflare".
	ACMEKeyProvider = "provider"
	// ACMEKeyZone is the zone's name, from cloudflare.zone.
	ACMEKeyZone = "zone"
	// ACMEKeyZoneID is the zone id that the Cloudflare API returned for
	// the zone's name. Nobody types it.
	ACMEKeyZoneID = "zone_id"
	// ACMEKeyCredential names the leaf and key that hold the DNS challenge
	// token, as path:key, so a reader learns where the token is without
	// reading it.
	ACMEKeyCredential = "credential"
	// ACMEKeyDirectory is the ACME directory from acme.directory, present
	// only when the config sets one.
	ACMEKeyDirectory = "directory"
	// ACMEKeyTermsConsent is "accept" when the config accepts the
	// directory's terms, and absent otherwise.
	ACMEKeyTermsConsent = "terms_consent"
	// ACMEKeyTermsAccepted, ACMEKeyTermsAcceptedBy, and
	// ACMEKeyTermsAcceptedAt record the terms address, who accepted, and
	// when, once the bloc build hands the acceptance over. Populate never
	// writes or removes them.
	ACMEKeyTermsAccepted   = "terms_accepted"
	ACMEKeyTermsAcceptedBy = "terms_accepted_by"
	ACMEKeyTermsAcceptedAt = "terms_accepted_at"
)

// The values that the acme leaf records.
const (
	// ACMESourceACME is the source value of a bloc whose acme section is on.
	ACMESourceACME = "acme"
	// ACMEProviderCloudflare is the only DNS provider today.
	ACMEProviderCloudflare = "cloudflare"
	// ACMETermsConsentAccept records a config that accepts the terms.
	ACMETermsConsentAccept = "accept"
)

// ErrACMERecordInvalid refuses a record with no zone or a zone id that
// isn't a plain identifier.
var ErrACMERecordInvalid = errors.New("the acme record needs a zone and a plain zone id")

// ErrACMELeafInvalid refuses an acme leaf with a key that doesn't hold
// text. The refusal names the key, never its value.
var ErrACMELeafInvalid = errors.New("the acme leaf holds a key that isn't text")

// ErrACMETermsRecordInvalid refuses a terms record with no terms address,
// no operator, or no time, or with a control character in either text.
var ErrACMETermsRecordInvalid = errors.New("the terms record needs the terms address, the operator, and the time")

// ACMEVault is the part of the vault the acme leaf needs. Safe
// implements it.
type ACMEVault interface {
	FirstRunVault
	Delete(path, key string) error
}

// ACMERecord is what populate records in the acme leaf.
type ACMERecord struct {
	// Zone is the zone's name.
	Zone string
	// ZoneID is the id the Cloudflare API returned for Zone.
	ZoneID string
	// Directory is the ACME directory, or empty for the default.
	Directory string
	// AcceptTerms records the config's acceptance of the terms.
	AcceptTerms bool
}

// ACMEConfigPath returns the acme leaf: secret/config/{bloc}/mgmt/acme.
// The admin, migration, and readonly policies read it.
func ACMEConfigPath(bloc string) string {
	return strings.Join([]string{SecretPrefix, ConfigPrefix, bloc, MgmtEnvType, ACMELeaf}, "/")
}

// DNSChallengeTokenPath returns the leaf that holds the DNS challenge
// token: secret/{bloc}-operator/dns-challenge. Only the admin policy
// reads the operator tree.
func DNSChallengeTokenPath(bloc string) string {
	return strings.Join([]string{SecretPrefix, bloc + operatorTreeSuffix, DNSChallengeLeaf}, "/")
}

// DNSChallengeCredential returns the token's location as path:key, the
// form the acme leaf records.
func DNSChallengeCredential(bloc string) string {
	return DNSChallengeTokenPath(bloc) + ":" + DNSChallengeTokenKey
}

// WriteACMERecord records rec in the bloc's acme leaf. It writes only
// when a key differs, removes the directory and the consent when rec no
// longer carries them, and keeps every key it doesn't own, such as the
// terms acceptance that the bloc build records. It reports whether it
// wrote anything.
func WriteACMERecord(store ACMEVault, bloc string, rec ACMERecord) (bool, error) {
	err := checkFirstRunArgs(store, bloc)
	if err != nil {
		return false, err
	}

	rec.Zone, rec.ZoneID = strings.TrimSpace(rec.Zone), strings.TrimSpace(rec.ZoneID)
	if rec.Zone == "" || !plainID(rec.ZoneID) {
		return false, ErrACMERecordInvalid
	}

	leafPath := ACMEConfigPath(bloc)

	current, err := readLeaf(store, leafPath)
	if err != nil {
		return false, err
	}

	want := map[string]interface{}{
		ACMEKeySource:     ACMESourceACME,
		ACMEKeyProvider:   ACMEProviderCloudflare,
		ACMEKeyZone:       rec.Zone,
		ACMEKeyZoneID:     rec.ZoneID,
		ACMEKeyCredential: DNSChallengeCredential(bloc),
	}

	var drop []string

	optional := map[string]string{ACMEKeyDirectory: strings.TrimSpace(rec.Directory)}
	if rec.AcceptTerms {
		optional[ACMEKeyTermsConsent] = ACMETermsConsentAccept
	} else {
		optional[ACMEKeyTermsConsent] = ""
	}

	for key, value := range optional {
		if value != "" {
			want[key] = value
		} else if _, ok := current[key]; ok {
			drop = append(drop, key)
		}
	}

	changed := map[string]interface{}{}

	for key, value := range want {
		if have, _ := current[key].(string); have != value {
			changed[key] = value
		}
	}

	if len(changed) > 0 {
		err = store.SetMultiple(leafPath, changed)
		if err != nil {
			return false, fmt.Errorf("writing the acme leaf %s: %w", leafPath, err)
		}
	}

	for _, key := range drop {
		err = store.Delete(leafPath, key)
		if err != nil {
			return false, fmt.Errorf("removing the key %s from the acme leaf %s: %w", key, leafPath, err)
		}
	}

	return len(changed) > 0 || len(drop) > 0, nil
}

// plainID reports whether s is a non-empty identifier of letters, digits,
// and dashes, which every Cloudflare zone id is.
func plainID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}

	for _, r := range s {
		ok := r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return false
		}
	}

	return true
}

// ACMEState is what the bloc build reads from the acme leaf.
type ACMEState struct {
	// Source is ACMESourceACME while the bloc's acme section is on, and
	// empty when the leaf is absent.
	Source string
	// Directory is the configured ACME directory, or empty for the
	// default.
	Directory string
	// Consent is true when the config accepts the directory's terms.
	Consent bool
	// TermsAccepted is the terms address the bloc build accepted, or
	// empty before it accepted any.
	TermsAccepted string
}

// ReadACMEState reads the bloc's acme leaf. An absent leaf reads as the
// zero state. A key that doesn't hold text is refused with
// ErrACMELeafInvalid, which names the key.
func ReadACMEState(store FirstRunVault, bloc string) (ACMEState, error) {
	err := checkFirstRunArgs(store, bloc)
	if err != nil {
		return ACMEState{}, err
	}

	leaf, err := readLeaf(store, ACMEConfigPath(bloc))
	if err != nil {
		return ACMEState{}, err
	}

	text := map[string]string{}

	for _, key := range []string{ACMEKeySource, ACMEKeyDirectory, ACMEKeyTermsConsent, ACMEKeyTermsAccepted} {
		value, ok := leafString(leaf, key)
		if !ok {
			return ACMEState{}, fmt.Errorf("%w: %s in %s", ErrACMELeafInvalid, key, ACMEConfigPath(bloc))
		}

		text[key] = strings.TrimSpace(value)
	}

	return ACMEState{
		Source:        text[ACMEKeySource],
		Directory:     text[ACMEKeyDirectory],
		Consent:       text[ACMEKeyTermsConsent] == ACMETermsConsentAccept,
		TermsAccepted: text[ACMEKeyTermsAccepted],
	}, nil
}

// ACMETermsRecord is the bloc build's acceptance of the ACME terms.
type ACMETermsRecord struct {
	// Terms is the terms address the directory named and the build
	// accepted.
	Terms string
	// By names the operator who ran the build, as user@host.
	By string
	// At is when the managing system took the acceptance.
	At time.Time
}

// RecordACMETerms writes rec into the bloc's acme leaf, with the time in
// UTC as RFC 3339. It writes only when a key differs and keeps every
// other key.
func RecordACMETerms(store FirstRunVault, bloc string, rec ACMETermsRecord) error {
	err := checkFirstRunArgs(store, bloc)
	if err != nil {
		return err
	}

	rec.Terms, rec.By = strings.TrimSpace(rec.Terms), strings.TrimSpace(rec.By)
	if rec.Terms == "" || rec.By == "" || rec.At.IsZero() || hasControl(rec.Terms) || hasControl(rec.By) {
		return ErrACMETermsRecordInvalid
	}

	leafPath := ACMEConfigPath(bloc)

	current, err := readLeaf(store, leafPath)
	if err != nil {
		return err
	}

	want := map[string]string{
		ACMEKeyTermsAccepted:   rec.Terms,
		ACMEKeyTermsAcceptedBy: rec.By,
		ACMEKeyTermsAcceptedAt: rec.At.UTC().Format(time.RFC3339),
	}

	changed := map[string]interface{}{}

	for key, value := range want {
		if have, _ := current[key].(string); have != value {
			changed[key] = value
		}
	}

	if len(changed) == 0 {
		return nil
	}

	err = store.SetMultiple(leafPath, changed)
	if err != nil {
		return fmt.Errorf("writing the terms record to the acme leaf %s: %w", leafPath, err)
	}

	return nil
}

// hasControl reports whether s holds a control character.
func hasControl(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}
