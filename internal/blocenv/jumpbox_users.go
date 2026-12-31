package blocenv

import (
	"bytes"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
	"golang.org/x/crypto/ssh"
)

// JumpboxUser is one login the jumpbox env file gives: a user name in the
// form the jumpbox takes, and the public keys that may log in as it, each
// in authorized_keys form with no options and no comment.
type JumpboxUser struct {
	Name    string
	SSHKeys []string
}

// The bounds of a jumpbox users value. A value past any of them is
// refused, so a request can never make the render read without limit.
const (
	maxJumpboxUsersEncoded = 256 << 10
	maxJumpboxUsers        = 256
	maxJumpboxUserKeys     = 32
	maxJumpboxNameLen      = 32
	minJumpboxRSABits      = 2048
)

// jumpboxShell is the login shell of every jumpbox user.
const jumpboxShell = "/bin/bash"

// reservedJumpboxNames are the accounts a stemcell or the jumpbox release
// already holds. A login under one of these names would take over a
// system account, so each is refused.
//
//nolint:gochecknoglobals // a fixed set
var reservedJumpboxNames = map[string]bool{
	"root": true, "daemon": true, "bin": true, "sys": true, "sync": true, "games": true,
	"man": true, "lp": true, "mail": true, "news": true, "uucp": true, "proxy": true,
	"www-data": true, "backup": true, "list": true, "irc": true, "gnats": true, "nobody": true,
	"syslog": true, "messagebus": true, "sshd": true, "vcap": true, "ubuntu": true,
	"uuidd": true, "tcpdump": true, "landscape": true, "pollinate": true, "polkitd": true,
	"tss": true, "dnsmasq": true, "chrony": true, "ntp": true, "admin": true, "staff": true,
	"jumpbox": true,
}

// jumpboxUserIn is one user as the request carries it.
type jumpboxUserIn struct {
	Name    string   `json:"name"`
	SSHKeys []string `json:"ssh_keys"`
}

// DecodeJumpboxUsers reads the jumpbox users a request carries: the
// standard base64 of a JSON list, each entry an object with a name and a
// list of ssh public keys. An empty value is no users.
//
// Each name is sanitized to the form the jumpbox takes: lower case, with
// every run of other characters made one hyphen, and no hyphen at either
// end. A name that is then empty, longer than 32 characters, does not
// start with a letter, or names a system account is refused, and so are
// two names that come out the same.
//
// Each key must be one ssh public key in authorized_keys form, with no
// options before it and nothing after its comment. The comment is
// dropped. A DSA key, an RSA key under 2048 bits, and a certificate are
// refused. A repeated key is kept once, and each user's keys and the users
// are sorted, so the env file is the same whatever order they arrive in.
// A user left with no key is left out, so that the jumpbox deactivates
// the login rather than keep its old keys.
//
// Private key material anywhere in the value is refused with
// CodeServicesJumpboxPrivateKey, and anything else wrong with
// CodeServicesJumpboxUsersInvalid. No refusal ever quotes a key.
func DecodeJumpboxUsers(encoded string) ([]JumpboxUser, error) {
	if encoded == "" {
		return nil, nil
	}

	if len(encoded) > maxJumpboxUsersEncoded {
		return nil, usersInvalid("the jumpbox users value is longer than %d bytes", maxJumpboxUsersEncoded)
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, usersInvalid("the jumpbox users value is not standard base64")
	}

	if privateKeyText(string(raw)) {
		return nil, mgmtenv.Refuse(CodeServicesJumpboxPrivateKey, "the jumpbox users value holds private key material, and only public keys may be sent")
	}

	in, err := decodeUsersJSON(raw)
	if err != nil {
		return nil, err
	}

	byName := map[string]bool{}
	out := make([]JumpboxUser, 0, len(in))

	for i, u := range in {
		name, err := jumpboxName(i, u.Name)
		if err != nil {
			return nil, err
		}

		if byName[name] {
			return nil, usersInvalid("user %d's name comes out as %s, which another user's name also does", i+1, name)
		}

		byName[name] = true

		keys, err := jumpboxKeys(name, u.SSHKeys)
		if err != nil {
			return nil, err
		}

		if len(keys) > 0 {
			out = append(out, JumpboxUser{Name: name, SSHKeys: keys})
		}
	}

	slices.SortFunc(out, func(a, b JumpboxUser) int { return strings.Compare(a.Name, b.Name) })

	return out, nil
}

// decodeUsersJSON reads raw as one JSON list of users, refusing any other
// value, a field the list does not know, and anything after the list.
func decodeUsersJSON(raw []byte) ([]jumpboxUserIn, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var in []jumpboxUserIn

	err := dec.Decode(&in)
	if err != nil {
		return nil, usersInvalid("the jumpbox users value is not a JSON list of users, each with a name and a list of ssh keys")
	}

	_, err = dec.Token()
	if !errors.Is(err, io.EOF) {
		return nil, usersInvalid("the jumpbox users value has more after its list")
	}

	if len(in) > maxJumpboxUsers {
		return nil, usersInvalid("the jumpbox users value names %d users, and at most %d are taken", len(in), maxJumpboxUsers)
	}

	return in, nil
}

// jumpboxName sanitizes the name of user i, counted from zero, and
// refuses one that cannot be a login.
func jumpboxName(i int, raw string) (string, error) {
	var b strings.Builder

	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}

	name := strings.TrimSuffix(b.String(), "-")

	switch {
	case name == "":
		return "", usersInvalid("user %d has no name the jumpbox can take, which needs a letter or digit", i+1)
	case len(name) > maxJumpboxNameLen:
		return "", usersInvalid("user %d's name comes out longer than %d characters", i+1, maxJumpboxNameLen)
	case name[0] < 'a' || name[0] > 'z':
		return "", usersInvalid("user %d's name comes out as %s, which does not start with a letter", i+1, name)
	case reservedJumpboxNames[name] || strings.HasPrefix(name, "systemd-"):
		return "", usersInvalid("user %d's name comes out as %s, which is a system account of the jumpbox", i+1, name)
	}

	return name, nil
}

// jumpboxKeys checks and normalizes the keys of the user name, and returns
// them once each, sorted.
func jumpboxKeys(name string, raw []string) ([]string, error) {
	if len(raw) > maxJumpboxUserKeys {
		return nil, usersInvalid("user %s has %d ssh keys, and at most %d are taken", name, len(raw), maxJumpboxUserKeys)
	}

	var keys []string

	for i, k := range raw {
		key, err := jumpboxKey(name, i, k)
		if err != nil {
			return nil, err
		}

		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	return keys, nil
}

// jumpboxKey checks key i, counted from zero, of the user name, and
// returns it as its type and base64 body alone.
func jumpboxKey(name string, i int, raw string) (string, error) {
	text := strings.TrimSpace(raw)

	if privateKeyText(text) || isPrivateKey(text) {
		return "", mgmtenv.Refuse(CodeServicesJumpboxPrivateKey, "ssh key %d of user %s is a private key, and only public keys may be sent", i+1, name)
	}

	bad := func(why string) error {
		return usersInvalid("ssh key %d of user %s %s", i+1, name, why)
	}

	if text == "" {
		return "", bad("is empty")
	}

	pub, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(text))

	switch {
	case err != nil:
		return "", bad("is not an ssh public key")
	case len(options) > 0:
		return "", bad("has options before it, which the jumpbox does not take")
	case len(bytes.TrimSpace(rest)) > 0, strings.ContainsAny(text, "\r\n"):
		return "", bad("is more than one line")
	}

	switch pub.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256:
	case ssh.KeyAlgoRSA:
		if rsaBits(pub) < minJumpboxRSABits {
			return "", bad("is an RSA key under 2048 bits")
		}
	default:
		return "", bad("is of type " + pub.Type() + ", which the jumpbox does not take")
	}

	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), nil
}

// rsaBits is the size of an RSA public key, or zero for any other key.
func rsaBits(pub ssh.PublicKey) int {
	c, ok := pub.(ssh.CryptoPublicKey)
	if !ok {
		return 0
	}

	k, ok := c.CryptoPublicKey().(*rsa.PublicKey)
	if !ok {
		return 0
	}

	return k.N.BitLen()
}

// privateKeyText reports whether s holds the header of a PEM private key,
// in any of the forms ssh tools write one.
func privateKeyText(s string) bool {
	return strings.Contains(s, "PRIVATE KEY") || strings.Contains(s, "PuTTY-User-Key-File")
}

// isPrivateKey reports whether s parses as a private key, with or without
// a passphrase.
func isPrivateKey(s string) bool {
	_, err := ssh.ParseRawPrivateKey([]byte(s))

	var missing *ssh.PassphraseMissingError

	return err == nil || errors.As(err, &missing)
}

// usersInvalid is a refusal of the jumpbox users value.
func usersInvalid(format string, args ...any) error {
	return mgmtenv.Refuse(CodeServicesJumpboxUsersInvalid, format, args...)
}

// jumpboxUsersParam is users as the jumpbox kit's params.users takes them.
// It is never nil, since the kit requires the parameter.
func jumpboxUsersParam(users []JumpboxUser) []any {
	out := make([]any, 0, len(users))

	for _, u := range users {
		out = append(out, yaml.MapSlice{
			item("name", u.Name),
			item("shell", jumpboxShell),
			item("ssh_keys", slices.Clone(u.SSHKeys)),
		})
	}

	return out
}
