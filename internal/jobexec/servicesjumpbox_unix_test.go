//go:build unix

package jobexec

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"golang.org/x/crypto/ssh"
)

// jumpboxUser is one user as the request env carries it.
type jumpboxUser struct {
	Name    string   `json:"name"`
	SSHKeys []string `json:"ssh_keys"`
}

// jumpboxUsersValue is users as the request env carries them.
func jumpboxUsersValue(t *testing.T, users ...jumpboxUser) string {
	t.Helper()

	b, err := json.Marshal(users)
	must(t, err)

	return base64.StdEncoding.EncodeToString(b)
}

// newPublicKey returns a new ed25519 public key in authorized_keys form.
func newPublicKey(t *testing.T) string {
	t.Helper()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)

	k, err := ssh.NewPublicKey(pub)
	must(t, err)

	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// jumpboxEnvFile is the jumpbox's env file as the run left it.
func jumpboxEnvFile(t *testing.T, f *servicesFake) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(f.repos, "jumpbox", testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
	must(t, err)

	return string(data)
}

func deploysOf(calls []string) []string {
	return slices.DeleteFunc(calls, func(c string) bool { return !strings.Contains(c, " deploy ") })
}

func TestJumpboxUsersRideTheRequestEnv(t *testing.T) {
	t.Parallel()

	got := passedEnv(map[string]string{"PATH": "/evil", envJumpboxUsers: "W10="})
	if want := []string{envJumpboxUsers + "=W10="}; !slices.Equal(got, want) {
		t.Errorf("passedEnv = %q, want %q", got, want)
	}

	if envJumpboxUsers != "OCFP_JUMPBOX_USERS" {
		t.Errorf("the key is named %q", envJumpboxUsers)
	}
}

func TestServicesMgmtGivesTheJumpboxTheRequestsUsers(t *testing.T) {
	t.Parallel()

	key := newPublicKey(t)
	f := servicesFakeWith(t)
	f.s.jumpboxUsers = jumpboxUsersValue(t, jumpboxUser{Name: "Jane.Doe", SSHKeys: []string{key + " jane@laptop"}})

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	env := jumpboxEnvFile(t, f)
	if !strings.Contains(env, "name: jane-doe") || !strings.Contains(env, key) || strings.Contains(env, "jane@laptop") {
		t.Errorf("the jumpbox env file does not give jane-doe the key alone:\n%s", env)
	}

	// Only the jumpbox's env file names users.
	for _, r := range servicesMgmtNames {
		data, err := os.ReadFile(filepath.Join(f.repos, r, testBlocBloc+"-mgmt.yml")) //nolint:gosec // the test's own file
		must(t, err)

		if r != "jumpbox" && strings.Contains(string(data), "users") {
			t.Errorf("the %s env file names users", r)
		}
	}
}

func TestServicesMgmtRefusesPrivateKeyMaterialBeforeWritingAnything(t *testing.T) {
	t.Parallel()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)

	block, err := ssh.MarshalPrivateKey(priv, "")
	must(t, err)

	pemText := string(pem.EncodeToMemory(block))

	f := servicesFakeWith(t)
	f.s.jumpboxUsers = jumpboxUsersValue(t, jumpboxUser{Name: "jane", SSHKeys: []string{pemText}})

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeServicesJumpboxPrivateKey)

	if calls := f.lines(t, "calls"); calls != nil {
		t.Errorf("genesis calls %q", calls)
	}

	if _, err := os.Stat(filepath.Join(f.repos, "jumpbox", testBlocBloc+"-mgmt.yml")); err == nil {
		t.Errorf("the jumpbox env file was written")
	}

	body := strings.Split(pemText, "\n")[1]
	for _, l := range got.logs {
		if strings.Contains(l, body) {
			t.Fatalf("the job's records hold private key material")
		}
	}
}

func TestServicesMgmtRefusesAnInvalidUsersValue(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.s.jumpboxUsers = jumpboxUsersValue(t, jumpboxUser{Name: "root", SSHKeys: []string{newPublicKey(t)}})

	code, got := runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeServicesJumpboxUsersInvalid)
}

func TestServicesOCFLeavesTheJumpboxUsersAlone(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.s.jumpboxUsers = "not base64 at all"

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}

func TestServicesRedeployTheJumpboxWhenItsUsersChange(t *testing.T) {
	t.Parallel()

	jane, joe := newPublicKey(t), newPublicKey(t)
	f := servicesFakeWith(t)
	f.s.jumpboxUsers = jumpboxUsersValue(t, jumpboxUser{Name: "jane", SSHKeys: []string{jane}}, jumpboxUser{Name: "joe", SSHKeys: []string{joe}})

	code, got := runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	// Joe leaves. The next run rewrites the jumpbox's env file without him
	// and deploys the jumpbox alone, so his login goes.
	must(t, os.Remove(filepath.Join(f.out, "calls")))
	f.s.jumpboxUsers = jumpboxUsersValue(t, jumpboxUser{Name: "jane", SSHKeys: []string{jane}})

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if deploys := deploysOf(f.lines(t, "calls")); !slices.Equal(deploys, []string{"jumpbox " + strings.Join(servicesDeployArgs(), " ")}) {
		t.Errorf("deploys %q", deploys)
	}

	if env := jumpboxEnvFile(t, f); strings.Contains(env, joe) || strings.Contains(env, "name: joe") || !strings.Contains(env, jane) {
		t.Errorf("the jumpbox env file still gives joe a login, or lost jane's")
	}

	if !strings.HasPrefix(got.finished("shield").Message, "skipped") {
		t.Errorf("shield said %q", got.finished("shield").Message)
	}

	// With the users unchanged, the tier is built and checked again.
	code, got = runServices(t, f, servicesMgmtTier)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeServicesExists)
}
