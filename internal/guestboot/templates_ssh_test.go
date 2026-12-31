package guestboot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sshOffLine = "logger -t ocfp-tailscale-watchdog tailscale.ssh is false in the bloc config; running tailscale up with Tailscale SSH off"

// The bloc's tailscale.ssh setting reaches every script that runs tailscale
// up. An off setting is passed as --ssh=false, because tailscale up refuses
// to run when a flag it was not given would change a setting.
func TestBootScripts_PassTheSSHSetting(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "firstboot-done")

	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for setting, want := range map[string]string{
		`"ssh":false,`: " --ssh=false ",
		`"ssh":true,`:  " --ssh ",
		``:             " --ssh ",
	} {
		cloud := filepath.Join(t.TempDir(), "guest.json")
		sku := `{` + setting + `"hostname":"bastion","authkey":"tskey-fake"}`

		if err := os.WriteFile(cloud, []byte(sku), 0o600); err != nil {
			t.Fatal(err)
		}

		onCloud := strings.NewReplacer(cloudGuestPath, cloud, "/var/lib/ocfp/firstboot-done", marker)

		for name, script := range map[string]string{
			"firstboot":       FirstbootScript,
			"watchdog":        WatchdogScript,
			"cloud firstboot": onCloud.Replace(cloudFirstboot()),
			"cloud watchdog":  onCloud.Replace(cloudWatchdog()),
		} {
			run := runBootScript(t, script, bootHost{serial: "tskey-fake", sku: sku, status: statusOffline})

			var up string

			for _, call := range run.calls {
				if strings.HasPrefix(call, "tailscale up ") {
					up = call
				}
			}

			if run.err != nil || !strings.Contains(up, want) {
				t.Errorf("%s with %q: want %q in %q (%v)\n%s", name, setting, want, up, run.err, run.out)
			}

			// A watchdog that reconnects with SSH off says why, once, before
			// it does so.
			wantLines := 0
			if strings.HasSuffix(name, "watchdog") && strings.Contains(want, "false") {
				wantLines = 1
			}

			said := 0

			for _, call := range run.calls {
				if strings.HasPrefix(call, "tailscale up ") {
					break
				}

				if call == sshOffLine {
					said++
				}
			}

			if said != wantLines {
				t.Errorf("%s with %q: %d lines about SSH before up, want %d\n%s", name, setting, said, wantLines, strings.Join(run.calls, "\n"))
			}
		}
	}
}
