package blocenv

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"golang.org/x/crypto/ssh"
)

// edKey returns a new ed25519 public key in authorized_keys form, with
// comment after it when comment is set.
func edKey(t *testing.T, comment string) string {
	t.Helper()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return authorizedLine(t, pub, comment)
}

// rsaKey returns a new RSA public key of bits in authorized_keys form.
func rsaKey(t *testing.T, bits int) string {
	t.Helper()

	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}

	return authorizedLine(t, &k.PublicKey, "")
}

func authorizedLine(t *testing.T, pub any, comment string) string {
	t.Helper()

	sk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sk)))
	if comment != "" {
		line += " " + comment
	}

	return line
}

// privateKey returns a new ed25519 private key in OpenSSH PEM form.
func privateKey(t *testing.T) string {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(block))
}

// encodeUsers is users as the request env carries them: base64 of the
// JSON list.
func encodeUsers(t *testing.T, users any) string {
	t.Helper()

	b, err := json.Marshal(users)
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(b)
}

type rawUser struct {
	Name    string   `json:"name"`
	SSHKeys []string `json:"ssh_keys"`
}

// wantNoKeyIn fails when the refusal of err quotes any of keys.
func wantNoKeyIn(t *testing.T, err error, keys ...string) {
	t.Helper()

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a refusal", err)
	}

	for _, k := range keys {
		for _, field := range strings.Fields(k) {
			if len(field) > 12 && strings.Contains(r.Reason, field) {
				t.Fatalf("the refusal quotes key material")
			}
		}
	}
}

func TestDecodeJumpboxUsersTakesAnEmptyValueAsNoUsers(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"", encodeUsers(t, []rawUser{}), base64.StdEncoding.EncodeToString([]byte("null"))} {
		users, err := DecodeJumpboxUsers(v)
		if err != nil || len(users) != 0 {
			t.Errorf("DecodeJumpboxUsers(%q) = %d users, %v", v, len(users), err)
		}
	}
}

func TestDecodeJumpboxUsersSanitizesNamesAndNormalizesKeys(t *testing.T) {
	t.Parallel()

	a, b, c := edKey(t, "jane@laptop"), edKey(t, ""), rsaKey(t, 2048)

	users, err := DecodeJumpboxUsers(encodeUsers(t, []rawUser{
		{Name: "Zed.Smith", SSHKeys: []string{c}},
		{Name: "Jane.Doe@example.com", SSHKeys: []string{"  " + a + "  ", b, a}},
	}))
	if err != nil {
		t.Fatal(err)
	}

	if len(users) != 2 || users[0].Name != "jane-doe-example-com" || users[1].Name != "zed-smith" {
		t.Fatalf("users are named %v", names(users))
	}

	// The comment is dropped, a repeated key is kept once, and the keys
	// are sorted, so the env file is the same whatever order they arrive.
	wantKeys := []string{strings.TrimSuffix(a, " jane@laptop"), b}
	slices.Sort(wantKeys)

	if !slices.Equal(users[0].SSHKeys, wantKeys) {
		t.Errorf("jane's keys are not the normalized, sorted set")
	}

	if !slices.Equal(users[1].SSHKeys, []string{c}) {
		t.Errorf("zed's key was changed")
	}
}

func TestDecodeJumpboxUsersLeavesOutAUserWithNoKey(t *testing.T) {
	t.Parallel()

	users, err := DecodeJumpboxUsers(encodeUsers(t, []rawUser{{Name: "nokey"}, {Name: "haskey", SSHKeys: []string{edKey(t, "")}}}))
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(names(users), []string{"haskey"}) {
		t.Errorf("users are %v, want only haskey", names(users))
	}
}

func TestDecodeJumpboxUsersRefusesPrivateKeyMaterial(t *testing.T) {
	t.Parallel()

	priv := privateKey(t)
	pub := edKey(t, "")

	for name, users := range map[string][]rawUser{
		"as a key":             {{Name: "jane", SSHKeys: []string{priv}}},
		"beside a public key":  {{Name: "jane", SSHKeys: []string{pub, priv}}},
		"as a name":            {{Name: priv, SSHKeys: []string{pub}}},
		"as a bare pem header": {{Name: "jane", SSHKeys: []string{"-----BEGIN RSA PRIVATE KEY-----"}}},
	} {
		_, err := DecodeJumpboxUsers(encodeUsers(t, users))
		wantCode(t, err, CodeServicesJumpboxPrivateKey)
		wantNoKeyIn(t, err, priv)

		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

func TestDecodeJumpboxUsersRefusesAnInvalidKey(t *testing.T) {
	t.Parallel()

	good := edKey(t, "")

	for name, key := range map[string]string{
		"empty":          "",
		"not a key":      "hello there",
		"bad base64":     "ssh-ed25519 AAAA!!!!",
		"options":        `command="/bin/sh" ` + good,
		"two keys":       good + "\n" + edKey(t, ""),
		"short rsa":      rsaKey(t, 1024),
		"quote":          good + " it's",
		"dsa":            "ssh-dss AAAAB3NzaC1kc3MAAACBAP",
		"trailing input": good + " comment\nextra",
	} {
		_, err := DecodeJumpboxUsers(encodeUsers(t, []rawUser{{Name: "jane", SSHKeys: []string{key}}}))
		if name == "quote" {
			// A comment is dropped, so a quote in it cannot reach the
			// jumpbox's shell script.
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}

			continue
		}

		wantCode(t, err, CodeServicesJumpboxUsersInvalid)
		wantNoKeyIn(t, err, key)

		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

func TestDecodeJumpboxUsersRefusesBadNames(t *testing.T) {
	t.Parallel()

	k := edKey(t, "")

	for name, users := range map[string][]rawUser{
		"empty":           {{Name: "", SSHKeys: []string{k}}},
		"only symbols":    {{Name: "...", SSHKeys: []string{k}}},
		"leading digit":   {{Name: "1jane", SSHKeys: []string{k}}},
		"too long":        {{Name: strings.Repeat("a", 33), SSHKeys: []string{k}}},
		"a system user":   {{Name: "root", SSHKeys: []string{k}}},
		"the bosh user":   {{Name: "vcap", SSHKeys: []string{k}}},
		"a systemd user":  {{Name: "systemd-network", SSHKeys: []string{k}}},
		"a collision":     {{Name: "jane.doe", SSHKeys: []string{k}}, {Name: "Jane_Doe", SSHKeys: []string{edKey(t, "")}}},
		"the same name":   {{Name: "jane", SSHKeys: []string{k}}, {Name: "jane", SSHKeys: []string{k}}},
		"a keyless twin":  {{Name: "jane", SSHKeys: []string{k}}, {Name: "JANE"}},
		"too many keys":   {{Name: "jane", SSHKeys: slices.Repeat([]string{k}, maxJumpboxUserKeys+1)}},
		"ascii lookalike": {{Name: "jäne", SSHKeys: []string{k}}, {Name: "j-ne", SSHKeys: []string{edKey(t, "")}}},
	} {
		_, err := DecodeJumpboxUsers(encodeUsers(t, users))
		wantCode(t, err, CodeServicesJumpboxUsersInvalid)

		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

func TestDecodeJumpboxUsersRefusesAMalformedValue(t *testing.T) {
	t.Parallel()

	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	for name, v := range map[string]string{
		"not base64":      "%%%",
		"not json":        b64("users"),
		"an object":       b64(`{"name":"jane"}`),
		"an unknown key":  b64(`[{"name":"jane","ssh_keys":[],"sudo":true}]`),
		"trailing data":   b64(`[] []`),
		"a key not text":  b64(`[{"name":"jane","ssh_keys":[1]}]`),
		"too long":        strings.Repeat("A", maxJumpboxUsersEncoded+4),
		"too many people": encodeUsers(t, slices.Repeat([]rawUser{{Name: "x"}}, maxJumpboxUsers+1)),
	} {
		_, err := DecodeJumpboxUsers(v)
		wantCode(t, err, CodeServicesJumpboxUsersInvalid)

		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

func TestRenderServicesMgmtGivesTheJumpboxItsUsers(t *testing.T) {
	t.Parallel()

	k := edKey(t, "")
	in := servicesInputs()
	in.JumpboxUsers = []JumpboxUser{{Name: "jane", SSHKeys: []string{k}}}

	r, err := RenderServicesMgmt(in)
	if err != nil {
		t.Fatal(err)
	}

	doc := parsed(t, service(t, r, "jumpbox").Body)

	users, ok := at(t, doc, "params", "users").([]any)
	if !ok || len(users) != 1 {
		t.Fatalf("params.users = %#v", at(t, doc, "params", "users"))
	}

	u, _ := users[0].(map[string]any)
	keys, _ := u["ssh_keys"].([]any)

	if u["name"] != "jane" || u["shell"] != "/bin/bash" || len(keys) != 1 || keys[0] != k {
		t.Errorf("the user renders as %#v", u)
	}

	// No other service is given the users.
	for _, s := range r.Services {
		if s.Service != "jumpbox" && strings.Contains(string(s.Body), "users") {
			t.Errorf("%s names users", s.Service)
		}
	}
}

func TestRenderServicesMgmtGivesTheJumpboxAnEmptyListWithNoUsers(t *testing.T) {
	t.Parallel()

	r, err := RenderServicesMgmt(servicesInputs())
	if err != nil {
		t.Fatal(err)
	}

	// The kit asks for params.users, so the env file sets it to the empty
	// list rather than leave the merge to fail.
	users, ok := at(t, parsed(t, service(t, r, "jumpbox").Body), "params", "users").([]any)
	if !ok || len(users) != 0 {
		t.Errorf("params.users = %#v, want an empty list", users)
	}
}

func names(users []JumpboxUser) []string {
	out := make([]string, 0, len(users))
	for _, u := range users {
		out = append(out, u.Name)
	}

	return out
}
