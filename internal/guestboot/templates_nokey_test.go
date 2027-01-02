package guestboot

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// PVE leaves the SMBIOS serial unset on a bastion whose bloc has no Tailscale
// key, and dmidecode then says "Not Specified". These tests run the two PVE
// scripts from end to end against fake commands, with and without a key.

const (
	keyedSKU = `{"v":1,"hostname":"bastion","tags":["tag:ocfp-bastion"],"ssh":true,"accept_dns":false,"accept_routes":false,"exit_node":"","advertise_routes":"10.0.0.0/24","cloudflare":{"token":"cf-fake"},"ingress":{"origin_ip":"10.0.0.9","ports":[80,443]}}`
	bareSKU  = `{"v":1,"data":{"serial":"ocfpdata"},"ingress":{"origin_ip":"10.0.0.9","ports":[80,443]}}`
	cfSKU    = `{"v":1,"data":{"serial":"ocfpdata"},"cloudflare":{"token":"cf-fake"},"ingress":{"origin_ip":"10.0.0.9","ports":[80,443]}}`

	statusOnline  = `{"Self":{"Online":true},"Peer":{"a":{"Online":true,"TailscaleIPs":["100.64.0.2"]}}}`
	statusAlone   = `{"Self":{"Online":true},"Peer":{}}`
	statusOffline = `{"Self":{"Online":false}}`
)

// bootHost is the machine a script runs on.
type bootHost struct {
	serial      string
	sku         string
	noTailscale bool // tailscale is not installed
	status      string
	pingFails   bool
}

type bootRun struct {
	err error
	out string
	// calls lists every fake command the script ran, in order, without the
	// dmidecode reads.
	calls []string
}

func (r bootRun) ran(prefix string) bool {
	return slices.ContainsFunc(r.calls, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

const bootRecord = "#!/bin/bash\nname=$(basename \"$0\")\necho \"$name $*\" >> \"${FAKE_LOG}\"\n"

// bootFakes are the commands the two scripts run. tailscale up refuses a key
// that is not one, as the real one does.
var bootFakes = map[string]string{
	"dmidecode": "#!/bin/bash\ncase \"$2\" in\n  system-family) echo ocfp-bastion ;;\n  system-serial-number) echo \"${FAKE_SERIAL}\" ;;\n  system-sku-number) echo \"${FAKE_SKU}\" ;;\nesac\n",
	"nft":       bootRecord + "case \"$1 $2\" in\n  \"list table\") [ -f \"${FAKE_NFT_STATE}\" ] || exit 1; cat \"${FAKE_NFT_STATE}\" ;;\n  \"delete table\") rm -f \"${FAKE_NFT_STATE}\" ;;\n  \"-f -\") cat > \"${FAKE_NFT_STATE}\" ;;\nesac\n",
	"curl":      bootRecord + "case \"$*\" in *tailscale.com/install.sh*) echo 'cp \"${FAKE_TAILSCALE}\" \"${FAKE_BIN}/tailscale\"' ;; esac\n",
	"systemctl": bootRecord + "[ \"$1\" = is-active ] && exit 1\nexit 0\n",
	"logger":    bootRecord, "flock": bootRecord, "sysctl": bootRecord, "sleep": bootRecord,
	"apt-get": bootRecord, "cloudflared": bootRecord, "dpkg": bootRecord, "sha256sum": bootRecord,
}

const bootTailscale = bootRecord + `case "$1" in
  status) echo "${FAKE_STATUS}" ;;
  ping) [ -z "${FAKE_PING_FAILS}" ] || exit 1 ;;
  up) case "$2" in --authkey=tskey-*) ;; *) echo 'invalid key' >&2; exit 1 ;; esac ;;
esac
`

// mapfileShim gives bash 3.2, which macOS ships as /bin/bash, the one
// builtin the watchdog needs from bash 4.
const mapfileShim = `if ! type mapfile >/dev/null 2>&1; then
mapfile() { local name="$2" line i=0; eval "$name=()"; while IFS= read -r line; do eval "$name[\$i]=\$line"; i=$((i+1)); done; }
fi
`

// runBootScript runs a whole script on host. The script sees only the fakes,
// jq, and /usr/bin and /bin, so no run can reach a real tailscale.
func runBootScript(t *testing.T, script string, host bootHost) bootRun {
	t.Helper()

	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq not installed")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")

	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, body := range bootFakes {
		writeBootFile(t, filepath.Join(bin, name), body)
	}

	installed := filepath.Join(dir, "tailscale.installed")
	writeBootFile(t, installed, bootTailscale)

	if !host.noTailscale {
		writeBootFile(t, filepath.Join(bin, "tailscale"), bootTailscale)
	}

	if err := os.Symlink(jq, filepath.Join(bin, "jq")); err != nil {
		t.Fatal(err)
	}

	for from, to := range map[string]string{
		// The script's own PATH line would add /usr/local/bin, where a
		// developer's real tailscale lives.
		datasetPathLine:                         ":",
		"/etc/sysctl.d/99-ocfp-ip-forward.conf": filepath.Join(dir, "forward.conf"),
		IngressLockPath:                         filepath.Join(dir, "ingress.lock"),
		IngressOriginPath:                       filepath.Join(dir, "ingress.json"),
	} {
		script = strings.ReplaceAll(script, from, to)
	}

	path := filepath.Join(dir, "script.sh")
	writeBootFile(t, path, script)

	shim := filepath.Join(dir, "shim.sh")
	writeBootFile(t, shim, mapfileShim)

	logFile := filepath.Join(dir, "calls.log")
	pingFails := ""

	if host.pingFails {
		pingFails = "1"
	}

	cmd := exec.Command("/bin/bash", path)
	cmd.Env = []string{
		"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir, "BASH_ENV=" + shim,
		"FAKE_BIN=" + bin, "FAKE_TAILSCALE=" + installed, "FAKE_LOG=" + logFile,
		"FAKE_NFT_STATE=" + filepath.Join(dir, "nft-state"),
		"FAKE_SERIAL=" + host.serial, "FAKE_SKU=" + host.sku,
		"FAKE_STATUS=" + host.status, "FAKE_PING_FAILS=" + pingFails,
	}

	out, runErr := cmd.CombinedOutput()
	raw, _ := os.ReadFile(logFile)

	var calls []string
	if text := strings.TrimSpace(string(raw)); text != "" {
		calls = strings.Split(strings.ReplaceAll(text, dir, "$DIR"), "\n")
	}

	return bootRun{err: runErr, out: string(out), calls: calls}
}

func writeBootFile(t *testing.T, path, body string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A bastion with a key runs exactly these commands.
func TestBootScripts_WithAKey(t *testing.T) {
	t.Parallel()

	const (
		up         = "tailscale up --authkey=tskey-fake --hostname=bastion --advertise-tags=tag:ocfp-bastion --ssh --accept-dns=false --accept-routes=false --advertise-routes=10.0.0.0/24"
		sysctl     = "sysctl -p $DIR/forward.conf"
		status     = "tailscale status --json"
		ping       = "tailscale ping --icmp --timeout 5s -c 1 100.64.0.2"
		cfInactive = "systemctl is-active --quiet cloudflared"
		cfLog      = "logger -t ocfp-tailscale-watchdog cloudflared inactive; restarting"
		cfRestart  = "systemctl restart cloudflared"
	)

	boot := []string{
		sysctl, up,
		"cloudflared service install cf-fake", "systemctl enable --now cloudflared",
		"flock 9", "nft delete table ip ocfp_ingress", "nft -f -",
	}
	ingress := []string{
		"flock 9", "nft list table ip ocfp_ingress",
		"logger -t ocfp-tailscale-watchdog ingress nft table missing; reinstalling", "nft -f -",
	}
	watchdog := func(rest ...string) []string { return append(slices.Clone(ingress), rest...) }
	reUp := []string{up, cfInactive, cfLog, cfRestart}

	for name, tc := range map[string]struct {
		script string
		host   bootHost
		want   []string
	}{
		"firstboot": {FirstbootScript, bootHost{}, boot},
		"firstboot installs tailscale": {
			FirstbootScript,
			bootHost{noTailscale: true},
			append([]string{"curl -fsSL https://tailscale.com/install.sh"}, boot...),
		},
		"watchdog online":        {WatchdogScript, bootHost{status: statusOnline}, watchdog(status, ping)},
		"watchdog with no peers": {WatchdogScript, bootHost{status: statusAlone}, watchdog(status)},
		"watchdog offline": {
			WatchdogScript,
			bootHost{status: statusOffline},
			watchdog(append([]string{status, "logger -t ocfp-tailscale-watchdog tailscale offline; running tailscale up"}, reUp...)...),
		},
		"watchdog wedged": {
			WatchdogScript,
			bootHost{status: statusOnline, pingFails: true},
			watchdog(append([]string{
				status, ping,
				"logger -t ocfp-tailscale-watchdog online but tun datapath wedged; restarting tailscaled",
				"systemctl restart tailscaled", "sleep 5",
			}, reUp...)...),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tc.host.serial, tc.host.sku = "tskey-fake", keyedSKU
			run := runBootScript(t, tc.script, tc.host)

			if run.err != nil {
				t.Fatalf("exit: %v\n%s", run.err, run.out)
			}

			if !slices.Equal(run.calls, tc.want) {
				t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(run.calls, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// noKeySerials are what the serial reads as on a bastion without a key.
var noKeySerials = []string{"Not Specified", ""}

// With no key and no tunnel a bastion has nothing to do with Tailscale, and
// both scripts succeed.
func TestBootScripts_WithoutAKeySucceed(t *testing.T) {
	t.Parallel()

	for _, serial := range noKeySerials {
		for name, tc := range map[string]struct {
			script string
			host   bootHost
		}{
			"firstboot":                          {FirstbootScript, bootHost{noTailscale: true}},
			"firstboot with tailscale installed": {FirstbootScript, bootHost{}},
			"watchdog":                           {WatchdogScript, bootHost{noTailscale: true}},
			"watchdog with tailscale installed":  {WatchdogScript, bootHost{status: statusOffline}},
		} {
			t.Run(name+" "+serial, func(t *testing.T) {
				t.Parallel()

				tc.host.serial, tc.host.sku = serial, bareSKU
				run := runBootScript(t, tc.script, tc.host)

				if run.err != nil {
					t.Errorf("exit: %v\n%s", run.err, run.out)
				}

				for _, bad := range []string{"tailscale up", "curl ", "logger -t ocfp-tailscale-watchdog tailscale offline"} {
					if run.ran(bad) {
						t.Errorf("ran %q:\n%s", bad, strings.Join(run.calls, "\n"))
					}
				}

				if tc.script == FirstbootScript && !run.ran("sysctl -p") {
					t.Errorf("IP forwarding was not set:\n%s", strings.Join(run.calls, "\n"))
				}

				if tc.script == WatchdogScript && !run.ran("nft -f -") {
					t.Errorf("the ingress table was not built:\n%s", strings.Join(run.calls, "\n"))
				}
			})
		}
	}
}

// A tunnel doesn't need Tailscale, so a bastion without a key still starts it
// and keeps it up, and never prints its token.
func TestBootScripts_WithoutAKeyStartATunnel(t *testing.T) {
	t.Parallel()

	ingress := []string{
		"flock 9", "nft list table ip ocfp_ingress",
		"logger -t ocfp-tailscale-watchdog ingress nft table missing; reinstalling", "nft -f -",
	}

	for _, serial := range noKeySerials {
		for name, tc := range map[string]struct {
			script string
			want   []string
		}{
			"firstboot": {FirstbootScript, []string{
				"sysctl -p $DIR/forward.conf",
				"cloudflared service install cf-fake", "systemctl enable --now cloudflared",
			}},
			"watchdog": {WatchdogScript, append(slices.Clone(ingress),
				"systemctl is-active --quiet cloudflared",
				"logger -t ocfp-tailscale-watchdog cloudflared inactive; restarting",
				"systemctl restart cloudflared",
			)},
		} {
			t.Run(name+" "+serial, func(t *testing.T) {
				t.Parallel()

				run := runBootScript(t, tc.script, bootHost{serial: serial, sku: cfSKU, noTailscale: true})

				if run.err != nil {
					t.Errorf("exit: %v\n%s", run.err, run.out)
				}

				if !slices.Equal(run.calls, tc.want) {
					t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(run.calls, "\n"), strings.Join(tc.want, "\n"))
				}

				if strings.Contains(run.out, "cf-fake") {
					t.Error("the tunnel token was printed")
				}
			})
		}
	}
}

// A bastion someone joined by hand has no key, and the watchdog still looks
// after its datapath without ever running tailscale up.
func TestWatchdogScript_WithoutAKeyStillHealsAHandJoinedNode(t *testing.T) {
	t.Parallel()

	healthy := runBootScript(t, WatchdogScript, bootHost{serial: "Not Specified", sku: bareSKU, status: statusOnline})
	if healthy.err != nil || !healthy.ran("tailscale ping --icmp") || healthy.ran("tailscale up") {
		t.Errorf("healthy node: %v\n%s", healthy.err, strings.Join(healthy.calls, "\n"))
	}

	wedged := runBootScript(t, WatchdogScript, bootHost{serial: "Not Specified", sku: bareSKU, status: statusOnline, pingFails: true})
	if wedged.err != nil || !wedged.ran("systemctl restart tailscaled") || wedged.ran("tailscale up") {
		t.Errorf("wedged node: %v\n%s", wedged.err, strings.Join(wedged.calls, "\n"))
	}
}

// The cloud scripts start a tunnel without Tailscale and read their key from
// the guest file, so none of the PVE handling belongs in them.
func TestCloudBootScripts_CarryNoPVEKeyHandling(t *testing.T) {
	t.Parallel()

	for name, script := range map[string]string{"firstboot": cloudFirstboot(), "watchdog": cloudWatchdog()} {
		for _, bad := range []string{"Not Specified", `if [[ -z "$authkey" ]]`} {
			if strings.Contains(script, bad) {
				t.Errorf("cloud %s carries %q", name, bad)
			}
		}
	}
}
