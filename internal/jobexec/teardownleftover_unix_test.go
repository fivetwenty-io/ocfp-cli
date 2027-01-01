//go:build unix

package jobexec

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
)

// tdOtherID is a director's own uuid, which its CPI writes in the owner tag
// of the VMs that it creates. It isn't the director_id of create-env.
const tdOtherID = "9e8d7c6b-5a49-4837-a615-04f3e2d1c0b9"

// tdCluster is a cluster that lists vms, and whose token sees all of them.
func tdCluster(vms ...string) pveAnswers {
	return pveAnswers{pveVMs: "[" + strings.Join(vms, ",") + "]", pveRights: `{"/vms":{"VM.Audit":1}}`}
}

// tdVM is a row of the cluster's VM list.
func tdVM(vmid int, node, tags string) string {
	return fmt.Sprintf(`{"type":"qemu","node":%q,"vmid":%d,"status":"running","tags":%q}`, node, vmid, tags)
}

// tdLeftoverFake is a mgmt teardown that is ready for mgmt-bosh, over a
// cluster that answers with api. edit changes the director's deploy record
// before the rescue copies it.
func tdLeftoverFake(t *testing.T, api pveAnswers, edit map[string]string) *tdMgmtFake {
	t.Helper()

	f := tdMgmtFakeWith(t, verbTeardownRescue)

	if edit != nil {
		whole := map[string]string{tdMgmt + "-state.json": tdCreateEnvState, tdMgmt + ".yml": tdMgmtManifest, tdMgmt + ".vars": tdMgmtVars}
		for name, body := range edit {
			whole[name] = body
		}

		f.mgmtKV.data[path.Join(recordsPath(tdMgmt), tdRecord)] = map[string]any{"action": "deploy", "artifacts": tdArtifacts(t, whole)}
	}

	f.rescued(t)
	f.vaultGone(t)

	f.t.pve = func(pvepool.Conn) (leftover.Getter, error) { return api, nil }

	return f
}

// kept fails the test if the run recorded the director as gone or retired a
// record of it.
func (f *tdMgmtFake) kept(t *testing.T) {
	t.Helper()

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdMgmtDeletedName)); !os.IsNotExist(err) {
		t.Errorf("a refused run recorded the director as deleted: %v", err)
	}

	for _, p := range []string{
		filepath.Join(f.tdDir(), tdRescueMarkerName),
		filepath.Join(f.tdDir(), tdDeleteEnvDir),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a refused run removed %s: %v", p, err)
		}
	}
}

// refusedLeftover runs mgmt-bosh, which must refuse at its verify step, and
// returns what the step says.
func refusedLeftover(t *testing.T, f *tdMgmtFake) string {
	t.Helper()

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	wantRefused(t, code, got, tdStepVerify, codeTeardownVerifyFailed)
	f.kept(t)

	msg := got.finished(tdStepVerify).Message
	for _, s := range []string{pveSecret, tdPVEToken} {
		if strings.Contains(msg+strings.Join(got.logs, "\n"), s) {
			t.Errorf("the job repeats %q", s)
		}
	}

	return msg
}

func TestTeardownRefusesADirectorVMLeftByItsOwnerTag(t *testing.T) {
	t.Parallel()

	// bosh create-env was canceled while it created the VM, so the state
	// names none, and set_vm_metadata never tagged its deployment.
	api := tdCluster(tdVM(3200, "pve1", "bosh-cpi;bosh-owner--"+tdDirectorID))
	f := tdLeftoverFake(t, api, map[string]string{
		tdMgmt + "-state.json": `{"director_id":"` + tdDirectorID + `","current_vm_cid":"","current_disk_id":"disk-1","disks":[{"cid":"disk-1"}]}`,
	})

	msg := refusedLeftover(t, f)
	for _, want := range []string{"VM 3200 on node pve1", "canceled or failed create", "check what it is", "run this job again"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}
}

func TestTeardownRefusesAVMLeftBesideTheDeletedOne(t *testing.T) {
	t.Parallel()

	api := tdCluster(tdVM(3201, "pve2", "bosh-cpi;deployment--"+tdMgmt+"-bosh"), tdVM(3202, "pve1", "BOSH-OWNER--"+strings.ToUpper(tdDirectorID)))
	f := tdLeftoverFake(t, api, nil)

	msg := refusedLeftover(t, f)
	for _, want := range []string{"VM 3201 on node pve2", "VM 3202 on node pve1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q lacks %q", msg, want)
		}
	}
}

// Only the exact tags count. A workload VM carries the director's own uuid
// as its owner, and no name or description is matched.
func TestTeardownLeavesOtherVMsAlone(t *testing.T) {
	t.Parallel()

	api := tdCluster(
		tdVM(4000, "pve1", "bosh-cpi;bosh-owner--"+tdOtherID+";deployment--cf"),
		tdVM(4001, "pve1", "deployment--"+tdMgmt+"-bosh-extra;bosh-owner--"+tdDirectorID+"-0"),
		tdVM(4002, "pve1", ""),
		// A VM that the CPI parks disks on.
		tdVM(4003, "pve1", "bosh-cpi;bosh-parker;director--"+tdDirectorID),
	)
	f := tdLeftoverFake(t, api, nil)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("mgmt-bosh = %d, %q, %q", code, got.steps(), got.finished(tdStepVerify).Message)
	}

	if w := got.warnings(); len(w) != 0 {
		t.Errorf("a check that saw everything warns %q", w)
	}
}

func TestTeardownRefusesWhenProxmoxDoesNotSayWhatIsLeft(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func(pvepool.Conn) (leftover.Getter, error){
		"no client": func(pvepool.Conn) (leftover.Getter, error) { return nil, errors.New(pveSecret + " " + tdPVEToken) },
		"no list": func(pvepool.Conn) (leftover.Getter, error) {
			return pveAnswers{pveRights: `{"/vms":{"VM.Audit":1}}`}, nil
		},
		"no rights": func(pvepool.Conn) (leftover.Getter, error) { return pveAnswers{pveVMs: `[]`}, nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdLeftoverFake(t, noVMs(), nil)
			f.t.pve = open

			if msg := refusedLeftover(t, f); !strings.Contains(msg, "could not check") {
				t.Errorf("the refusal %q does not say it could not check", msg)
			}
		})
	}
}

func TestTeardownRefusesWhenTheRecordedCredentialsCannotBeRead(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]map[string]string{
		"no properties": {tdMgmt + ".yml": "name: bosh\n"},
		"no vars":       {tdMgmt + ".vars": "director_name: bosh\n"},
		"no credential": {tdMgmt + ".vars": strings.ReplaceAll(tdMgmtVars, "pve_api_token: "+tdPVEToken, `pve_api_token: ""`)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdLeftoverFake(t, noVMs(), edit)
			f.t.pve = func(pvepool.Conn) (leftover.Getter, error) {
				t.Error("the run reached Proxmox VE without the credentials")

				return noVMs(), nil
			}

			if msg := refusedLeftover(t, f); !strings.Contains(msg, "could not check") {
				t.Errorf("the refusal %q does not say it could not check", msg)
			}
		})
	}
}

func TestTeardownReadsProxmoxWithTheRecordedCredentials(t *testing.T) {
	t.Parallel()

	token := pvepool.Conn{Host: "pve.example.test", Port: 8006, APIToken: tdPVEToken}
	user := pvepool.Conn{Host: "pve.example.test", Port: 8006, Username: "cpi@pve", Password: tdPVEPass}
	byUser := strings.ReplaceAll(strings.ReplaceAll(tdMgmtVars, "pve_api_token: "+tdPVEToken, `pve_api_token: ""`), `pve_password: ""`, "pve_password: "+tdPVEPass)

	for name, c := range map[string]struct {
		edit map[string]string
		want pvepool.Conn
	}{
		"an API token":            {nil, token},
		"a user and its password": {map[string]string{tdMgmt + ".vars": byUser}, user},
		"verify_ssl true": {
			map[string]string{tdMgmt + ".vars": strings.ReplaceAll(tdMgmtVars, "pve_verify_ssl: false", "pve_verify_ssl: true")},
			pvepool.Conn{Host: "pve.example.test", Port: 8006, APIToken: tdPVEToken, VerifySSL: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdLeftoverFake(t, noVMs(), c.edit)

			var got []pvepool.Conn

			f.t.pve = func(conn pvepool.Conn) (leftover.Getter, error) {
				got = append(got, conn)

				return noVMs(), nil
			}

			code, run := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
			if code != 0 {
				t.Fatalf("mgmt-bosh = %d, %q, %q", code, run.steps(), run.finished(tdStepVerify).Message)
			}

			if len(got) != 1 || got[0] != c.want {
				t.Errorf("the run opened %+v, want %+v", redactedConns(got), c.want.Redacted())
			}
		})
	}
}

func redactedConns(in []pvepool.Conn) []pvepool.Conn {
	out := make([]pvepool.Conn, 0, len(in))
	for _, c := range in {
		out = append(out, c.Redacted())
	}

	return out
}

// wantCheckWarning fails the test unless the run succeeded with a warning
// that names the verb to check with.
func wantCheckWarning(t *testing.T, f *tdMgmtFake, want string) {
	t.Helper()

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("mgmt-bosh = %d, %q, %q", code, got.steps(), got.finished(tdStepVerify).Message)
	}

	w := strings.Join(got.warnings(), "\n")
	for _, s := range []string{want, "ocfp --bloc " + testBlocBloc + " teardown pve-check"} {
		if !strings.Contains(w, s) {
			t.Errorf("the warnings %q lack %q", w, s)
		}
	}
}

func TestTeardownWarnsWhenTheTokenCannotSeeEveryVM(t *testing.T) {
	t.Parallel()

	api := pveAnswers{pveVMs: `[]`, pveRights: `{"/vms":{"VM.Audit":0}}`}

	wantCheckWarning(t, tdLeftoverFake(t, api, nil), "cannot see every VM")
}

// With no director_id in the state, only the deployment tag can be matched.
func TestTeardownChecksByDeploymentAloneWithoutADirectorID(t *testing.T) {
	t.Parallel()

	edit := map[string]string{tdMgmt + "-state.json": `{"current_vm_cid":"vm-1","current_disk_id":"disk-1","disks":[{"cid":"disk-1"}]}`}

	wantCheckWarning(t, tdLeftoverFake(t, tdCluster(tdVM(4000, "pve1", "bosh-owner--")), edit), "no director_id")

	f := tdLeftoverFake(t, tdCluster(tdVM(3201, "pve2", "deployment--"+tdMgmt+"-bosh")), edit)
	if msg := refusedLeftover(t, f); !strings.Contains(msg, "VM 3201 on node pve2") {
		t.Errorf("the refusal %q does not name the VM", msg)
	}
}

// bosh delete-env removed its state, so the second run skips it and checks
// again.
func TestTeardownSucceedsOnceTheLeftoverVMIsGone(t *testing.T) {
	t.Parallel()

	f := tdLeftoverFake(t, tdCluster(tdVM(3201, "pve2", "deployment--"+tdMgmt+"-bosh")), nil)
	refusedLeftover(t, f)

	f.t.pve = func(pvepool.Conn) (leftover.Getter, error) { return noVMs(), nil }

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code != 0 {
		t.Fatalf("a second mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
	}

	if msg := got.finished(tdStepDeleteEnv).Message; !strings.HasPrefix(msg, "skipped") {
		t.Errorf("the second delete-env says %q", msg)
	}

	if _, err := os.Stat(filepath.Join(f.tdDir(), tdMgmtDeletedName)); err != nil {
		t.Errorf("the second run did not record the director as deleted: %v", err)
	}
}

func TestTeardownDoesNotReadProxmoxWhenNothingIsToBeRecorded(t *testing.T) {
	t.Parallel()

	f := tdLeftoverFake(t, noVMs(), nil)
	never := func(pvepool.Conn) (leftover.Getter, error) {
		t.Error("the run read Proxmox VE")

		return noVMs(), nil
	}

	f.t.pve, f.dry = never, true
	if code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh); code != 0 {
		t.Fatalf("a dry mgmt-bosh = %d, %q", code, got.steps())
	}

	f.dry = false
	f.t.pve = func(pvepool.Conn) (leftover.Getter, error) { return noVMs(), nil }

	if code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh); code != 0 {
		t.Fatalf("mgmt-bosh = %d, %q", code, got.steps())
	}

	f.t.pve = never
	if code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh); code != 0 {
		t.Fatalf("mgmt-bosh of a recorded deletion = %d, %q", code, got.steps())
	}
}

// tdLiteralManifest is a manifest that holds the CPI's connection as values,
// with no variable in it.
const tdLiteralManifest = `name: bosh
cloud_provider:
  properties:
    pve:
      host: pve.example.test
      port: 8007
      user: cpi@pve
      password: ` + tdPVEPass + `
      api_token: ` + tdPVEToken + `
      verify_ssl: false
`

func TestTeardownReadsAConnectionWrittenAsValues(t *testing.T) {
	t.Parallel()

	byUser := strings.Replace(tdLiteralManifest, "api_token: "+tdPVEToken, `api_token: ""`, 1)
	verified := strings.Replace(tdLiteralManifest, "verify_ssl: false", "verify_ssl: true", 1)
	noVerify := strings.Replace(tdLiteralManifest, "      verify_ssl: false\n", "", 1)

	for name, c := range map[string]struct {
		manifest string
		want     pvepool.Conn
	}{
		"an API token":            {tdLiteralManifest, pvepool.Conn{Host: "pve.example.test", Port: 8007, APIToken: tdPVEToken}},
		"a user and its password": {byUser, pvepool.Conn{Host: "pve.example.test", Port: 8007, Username: "cpi@pve", Password: tdPVEPass}},
		"verify_ssl true":         {verified, pvepool.Conn{Host: "pve.example.test", Port: 8007, APIToken: tdPVEToken, VerifySSL: true}},
		// The CPI verifies when verify_ssl is absent.
		"no verify_ssl": {noVerify, pvepool.Conn{Host: "pve.example.test", Port: 8007, APIToken: tdPVEToken, VerifySSL: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdLeftoverFake(t, noVMs(), map[string]string{tdMgmt + ".yml": c.manifest, tdMgmt + ".vars": "director_name: bosh\n"})

			var got []pvepool.Conn

			f.t.pve = func(conn pvepool.Conn) (leftover.Getter, error) {
				got = append(got, conn)

				return noVMs(), nil
			}

			code, run := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
			if code != 0 {
				t.Fatalf("mgmt-bosh = %d, %q, %q", code, run.steps(), run.finished(tdStepVerify).Message)
			}

			if len(got) != 1 || got[0] != c.want {
				t.Errorf("the run opened %+v, want %+v", redactedConns(got), c.want.Redacted())
			}
		})
	}
}

// A connection whose certificate the run cannot verify is never tried again
// without verification.
func TestTeardownDoesNotDropVerificationAfterAFailedRead(t *testing.T) {
	t.Parallel()

	manifest := strings.Replace(tdLiteralManifest, "verify_ssl: false", "verify_ssl: true", 1)
	f := tdLeftoverFake(t, noVMs(), map[string]string{tdMgmt + ".yml": manifest})

	var verified []bool

	f.t.pve = func(conn pvepool.Conn) (leftover.Getter, error) {
		verified = append(verified, conn.VerifySSL)

		return pveAnswers{}, nil
	}

	refusedLeftover(t, f)

	if len(verified) != 1 || !verified[0] {
		t.Errorf("the run opened connections with verification %v, want one, verified", verified)
	}
}

// Proxmox VE behind a CA that the bastion doesn't trust is refused by name,
// without the error's own text, and no request is sent to it unverified.
func TestTeardownSaysACertificateCannotBeVerified(t *testing.T) {
	t.Parallel()

	byUser := strings.Replace(tdLiteralManifest, "api_token: "+tdPVEToken, `api_token: ""`, 1)

	for name, manifest := range map[string]string{"an API token": tdLiteralManifest, "a user and its password": byUser} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32

			// Its certificate is signed by its own CA.
			srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
			t.Cleanup(srv.Close)

			host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}

			manifest = strings.NewReplacer("host: pve.example.test", "host: "+host, "port: 8007", "port: "+port, "verify_ssl: false", "verify_ssl: true").Replace(manifest)
			f := tdLeftoverFake(t, noVMs(), map[string]string{tdMgmt + ".yml": manifest, tdMgmt + ".vars": "director_name: bosh\n"})
			f.t.pve = hostPVE

			msg := refusedLeftover(t, f)
			for _, want := range []string{"could not check", "certificate could not be verified"} {
				if !strings.Contains(msg, want) {
					t.Errorf("the refusal %q lacks %q", msg, want)
				}
			}

			for _, raw := range []string{"x509", "tls:", "authority", "https://"} {
				if strings.Contains(msg, raw) {
					t.Errorf("the refusal %q holds the error's own text %q", msg, raw)
				}
			}

			if n := requests.Load(); n != 0 {
				t.Errorf("the server got %d requests over a connection nobody verified", n)
			}
		})
	}
}

// Only a value that is one whole variable of a plain name is read from the
// vars. The refusal names the property and never its value.
func TestTeardownRefusesAPropertyItCannotResolve(t *testing.T) {
	t.Parallel()

	with := func(old, line string) map[string]string {
		return map[string]string{tdMgmt + ".yml": strings.Replace(tdMgmtManifest, old, line, 1)}
	}

	for name, c := range map[string]struct {
		edit map[string]string
		key  string
	}{
		"a dotted name":   {with("((pve_api_token))", "((pve_api_token.secret))"), "api_token"},
		"embedded":        {with("((pve_api_token))", tdPVEToken+"-((pve_user))"), "api_token"},
		"two variables":   {with("((pve_host_operator))", "((pve_user))((pve_host_operator))"), "host"},
		"a missing name":  {with("((pve_password))", "((pve_missing))"), "password"},
		"a missing flag":  {with("((pve_verify_ssl))", "((pve_missing))"), "verify_ssl"},
		"not in the vars": {map[string]string{tdMgmt + ".vars": "director_name: bosh\n"}, "host"},
		"a missing port":  {with("((pve_port))", "((pve_missing))"), "port"},
		// A default stands in only for a property that the manifest leaves
		// out, never for one that has no value.
		"an empty port variable": {map[string]string{tdMgmt + ".vars": strings.ReplaceAll(tdMgmtVars, "pve_port: 8006", "pve_port:")}, "port"},
		"an empty flag variable": {map[string]string{tdMgmt + ".vars": strings.ReplaceAll(tdMgmtVars, "pve_verify_ssl: false", "pve_verify_ssl:")}, "verify_ssl"},
		"a port with no value":   {with("port: ((pve_port))", "port:"), "port"},
		"a variable in the vars": {map[string]string{tdMgmt + ".vars": strings.ReplaceAll(tdMgmtVars, "pve_api_token: "+tdPVEToken, "pve_api_token: "+tdPVEToken+"-((other))")}, "api_token"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := tdLeftoverFake(t, noVMs(), c.edit)
			f.t.pve = func(pvepool.Conn) (leftover.Getter, error) {
				t.Error("the run reached Proxmox VE without the whole connection")

				return noVMs(), nil
			}

			msg := refusedLeftover(t, f)
			for _, want := range []string{"could not check", "cloud_provider.properties.pve." + c.key} {
				if !strings.Contains(msg, want) {
					t.Errorf("the refusal %q lacks %q", msg, want)
				}
			}
		})
	}
}
