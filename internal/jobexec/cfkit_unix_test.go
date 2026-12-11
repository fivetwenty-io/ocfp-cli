//go:build unix

package jobexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

// cfFitFeatures are the features the CF env can name, all of which a fit
// kit knows.
var cfFitFeatures = []string{
	"ocfp", "haproxy", "self-signed", "pve-blobstore", "source-releases", "stratos-integration", "nfs-volume-services",
}

// cfKitFiles are a cf kit's kit.yml, which names the IaaSes it supports,
// and its blueprint hook, which knows features, by their paths in the kit.
func cfKitFiles(supports, features []string) map[string]string {
	manifest := "---\nname: cf\nversion: " + blocenv.CFKitVersion + "\nsupports:\n"
	for _, s := range supports {
		manifest += "- " + s + "\n"
	}

	hook := "package Genesis::Hook::Blueprint::CF;\nmy @known = (\n"
	for _, f := range features {
		hook += "\t'" + f + "',\n"
	}

	return map[string]string{"kit.yml": manifest, "hooks/blueprint.pm": hook + ");\n"}
}

// fitCFKit is a kit that builds every env the CF verbs render.
func fitCFKit() map[string]string {
	return cfKitFiles([]string{"aws", "pve"}, cfFitFeatures)
}

// writeCFKitTarball writes files as a kit tarball at p, under the
// directory that genesis gives a kit release.
func writeCFKitTarball(t *testing.T, p string, files map[string]string) {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for name, body := range files {
		must(t, tw.WriteHeader(&tar.Header{Name: "cf-" + blocenv.CFKitVersion + "/" + name, Mode: 0o644, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		must(t, err)
	}

	must(t, tw.Close())
	must(t, gz.Close())
	must(t, os.WriteFile(p, buf.Bytes(), 0o600))
}

// writeCFDevKit writes files as the kit checkout linked into the cf
// repository.
func writeCFDevKit(t *testing.T, f *cfFake, files map[string]string) {
	t.Helper()

	for name, body := range files {
		p := filepath.Join(f.repos, "cf", "dev", name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, []byte(body), 0o600))
	}
}

// wantNoAddSecrets fails the test when genesis was asked for secrets, which
// a preflight refusal must stop before.
func wantNoAddSecrets(t *testing.T, f *cfFake) {
	t.Helper()

	if exists(f.out, "calls") && strings.Contains(f.read(t, "calls"), "add-secrets") {
		t.Errorf("genesis ran add-secrets after the refusal: %q", f.read(t, "calls"))
	}
}

// A kit that cannot build on Proxmox VE, such as a cf 2.x release, is a
// preflight refusal before genesis generates a single secret.
func TestCFCreateRefusesAKitThatCannotBuildOnPVE(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	writeCFKitTarball(t, cfHeldKit(f, blocenv.CFKitVersion), cfKitFiles([]string{"aws", "openstack"}, cfFitFeatures))

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "Proxmox VE") || !strings.Contains(msg, "cf "+blocenv.CFKitVersion) {
		t.Errorf("the refusal %q does not say the kit lacks Proxmox VE", msg)
	}

	wantNoAddSecrets(t, f)
}

func TestCFCreateRefusesAKitThatLacksAFeature(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	writeCFKitTarball(t, cfHeldKit(f, blocenv.CFKitVersion), cfKitFiles([]string{"pve"}, []string{"ocfp", "haproxy", "self-signed"}))

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

	msg := got.finished(blocStepPreflight).Message
	for _, want := range []string{"pve-blobstore", "source-releases", "stratos-integration"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal %q does not name %s", msg, want)
		}
	}

	if strings.Contains(msg, "self-signed") {
		t.Errorf("the refusal %q names a feature the kit knows", msg)
	}

	wantNoAddSecrets(t, f)
}

func TestCFCreateRefusesAKitItCannotRead(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	must(t, os.WriteFile(cfHeldKit(f, blocenv.CFKitVersion), []byte("not a tarball"), 0o600))

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)
	wantNoAddSecrets(t, f)
}

// In dev mode the check reads the kit checkout, which is what genesis
// builds from, so a stale checkout is refused and a current one deploys.
func TestCFCreateChecksTheDevKit(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.useDevKit()
	writeCFDevKit(t, f, cfKitFiles([]string{"pve"}, []string{"ocfp", "haproxy", "self-signed", "pve-blobstore", "source-releases"}))

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeCFPreflightFailed)

	if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "stratos-integration") || !strings.Contains(msg, "dev") {
		t.Errorf("the refusal %q does not name the dev kit's missing feature", msg)
	}

	wantNoAddSecrets(t, f)

	writeCFDevKit(t, f, fitCFKit())

	code, got = runCF(t, f, verbCFCreate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}
}
