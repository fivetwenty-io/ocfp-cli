package guestboot

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

const (
	ingressOnlyExec      = "ExecStart=/usr/local/sbin/ocfp-tailscale-watchdog --ingress-only"
	ingressExecCondition = "ExecCondition=/bin/grep -q -- --ingress-only /usr/local/sbin/ocfp-tailscale-watchdog"
)

// The nft table lives only in the kernel, so a cold start leaves a bastion with
// no ingress until the watchdog timer first fires. The ingress unit rebuilds it
// early in every boot.
func TestIngressService_RunsTheWatchdogInIngressOnlyMode(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		"Type=oneshot",
		ingressOnlyExec,
		"After=ocfp-dataset.service ocfp-firstboot.service",
		ingressExecCondition,
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(IngressService, want) {
			t.Errorf("IngressService is missing %q:\n%s", want, IngressService)
		}
	}
}

// Loading the table needs no network, and the rule matches tailscale0 by name,
// so waiting for the network only delays the unit.
func TestIngressService_DoesNotWaitForTheNetwork(t *testing.T) {
	t.Parallel()

	if strings.Contains(IngressService, "network-online") {
		t.Errorf("IngressService must not order on network-online.target:\n%s", IngressService)
	}
}

// Every writer of the table takes the same lock, and the check happens inside
// it, so concurrent runs cannot append duplicate rules.
func TestIngressWriters_SerializeOnTheSharedLock(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ script, first string }{
		"watchdog":        {WatchdogScript, "nft list table ip ocfp_ingress"},
		"cloud watchdog":  {cloudWatchdog(), "nft list table ip ocfp_ingress"},
		"firstboot":       {FirstbootScript, "nft delete table ip ocfp_ingress"},
		"cloud firstboot": {cloudFirstboot(), "nft delete table ip ocfp_ingress"},
	} {
		lock := strings.Index(tc.script, "flock")
		first := strings.Index(tc.script, tc.first)

		if lock < 0 || first < 0 || lock > first {
			t.Errorf("%s: flock (%d) must come before %q (%d)", name, lock, tc.first, first)
		}

		if !strings.Contains(tc.script, IngressLockPath) {
			t.Errorf("%s: does not use the shared lock file %s", name, IngressLockPath)
		}
	}
}

// ingressOnlyExit opens the watchdog's ingress-only exit, which judges the
// ingress block's result before any tailscale logic.
const ingressOnlyExit = "\"--ingress-only\" ]]; then\n  if [[ -n \"$ing_invalid\" ]]; then"

// A bastion with no ingress configured has nothing to build, so its
// ingress unit stays green, as a logged no-op that leaves nft alone.
func TestWatchdogScript_IngressOnlyIsANoOpWithNoOrigin(t *testing.T) {
	t.Parallel()

	for name, script := range map[string]string{
		"pve":   WatchdogScript,
		"cloud": strings.ReplaceAll(cloudWatchdog(), "cat /etc/ocfp/guest.json", `echo '{"hostname":"b"}'`),
	} {
		run := runIngressOnlyFiles(t, script, map[string]string{
			"/var/lib/ocfp/firstboot-done": "no-firstboot-marker",
			IngressOriginPath:              "no-ingress.json",
		}, map[string]string{"dmidecode": noIngressSKU}, nil)

		if run.err != nil {
			t.Errorf("%s: --ingress-only with no origin must exit 0: %v\n%s", name, run.err, run.out)
		}

		if !strings.Contains(run.calls, "logger -t ocfp-tailscale-watchdog no ingress origin") {
			t.Errorf("%s: the no-op must be logged\ncalls:\n%s", name, run.calls)
		}

		if strings.Contains(run.calls, "nft ") || strings.Contains(run.calls, "tailscale ") || run.table != "" {
			t.Errorf("%s: a no-op run touched nft or tailscale\ncalls:\n%s", name, run.calls)
		}
	}
}

// An nft that accepts the table yet holds none afterward has built nothing,
// so the ingress unit must fail.
func TestWatchdogScript_IngressOnlyFailsWhenNoTableIsLeft(t *testing.T) {
	t.Parallel()

	for name, script := range map[string]string{
		"pve":   WatchdogScript,
		"cloud": strings.ReplaceAll(cloudWatchdog(), "cat /etc/ocfp/guest.json", `echo '{"ingress":{"origin_ip":"10.0.0.9","ports":[80,443]}}'`),
	} {
		run := runIngressOnlyWith(t, script, map[string]string{"/var/lib/ocfp/firstboot-done": "no-firstboot-marker"},
			map[string]string{"nft": "#!/bin/bash\necho \"nft $*\" >> \"${FAKE_LOG}\"\n[ \"$1 $2\" = \"list table\" ] && exit 1\ncat >/dev/null\nexit 0\n"})

		if run.err == nil {
			t.Errorf("%s: --ingress-only that left no table must exit non-zero\n%s", name, run.out)
		}

		if !strings.Contains(run.calls, "logger -t ocfp-tailscale-watchdog the ingress table is missing") {
			t.Errorf("%s: the missing table must be logged\ncalls:\n%s", name, run.calls)
		}
	}
}

// A unit that reports success with no table hides the failure, so a missing or
// broken jq must fail the ingress-only run.
func TestWatchdogScript_IngressOnlyFailsWhenJQCannotRun(t *testing.T) {
	t.Parallel()

	for name, script := range map[string]string{"pve": WatchdogScript, "cloud": cloudWatchdog()} {
		run := runIngressOnlyWith(t, script, map[string]string{"/var/lib/ocfp/firstboot-done": "no-firstboot-marker"},
			map[string]string{"jq": "#!/bin/bash\nexit 127\n"})

		if run.err == nil {
			t.Errorf("%s: --ingress-only must exit non-zero when jq cannot run\n%s", name, run.out)
		}

		if run.table != "" {
			t.Errorf("%s: no table should be built:\n%s", name, run.table)
		}

		if !strings.Contains(run.calls, "logger") {
			t.Errorf("%s: the failure must be logged\ncalls:\n%s", name, run.calls)
		}
	}
}

// The unit has to carry no nft logic of its own, or it could drift from the
// table the watchdog keeps.
func TestIngressService_CarriesNoIngressLogicOfItsOwn(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"nft", "ocfp_ingress", "dnat", "tailscale0"} {
		if strings.Contains(IngressService, bad) {
			t.Errorf("IngressService must reuse the watchdog's ingress block, found %q", bad)
		}
	}
}

// There is one ingress block, in the watchdog, and the ingress-only exit comes
// right after it and before any tailscale logic.
func TestWatchdogScript_IngressOnlyExitsAfterIngressBlockBeforeTailscale(t *testing.T) {
	t.Parallel()

	if n := strings.Count(WatchdogScript, IngressNftTable); n != 1 {
		t.Fatalf("WatchdogScript embeds the shared nft table %d times, want 1", n)
	}

	block := strings.Index(WatchdogScript, IngressNftTable)
	exit := strings.Index(WatchdogScript, ingressOnlyExit)
	status := strings.Index(WatchdogScript, "tailscale status")

	if exit < 0 {
		t.Fatal("WatchdogScript has no --ingress-only exit")
	}

	if exit < block {
		t.Error("--ingress-only exits before the ingress block runs")
	}

	if status < 0 || exit > status {
		t.Error("--ingress-only must exit before the first tailscale call")
	}

	for _, line := range strings.Split(WatchdogScript[:exit], "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}

		for _, tool := range []string{"tailscale ", "systemctl ", "cloudflared "} {
			if strings.Contains(line, tool) {
				t.Errorf("%q runs before the --ingress-only exit: %s", tool, line)
			}
		}
	}
}

// The rule matches the interface by name, so nft loads it before tailscale0
// exists. Nothing in the table or the ingress block waits on the interface.
func TestIngressNftTable_MatchesInterfaceByName(t *testing.T) {
	t.Parallel()

	if !strings.Contains(IngressNftTable, `iifname "tailscale0"`) {
		t.Error("the table must match the interface with iifname, which is a string match")
	}

	if strings.Contains(IngressNftTable, `iif "tailscale0"`) || strings.Contains(IngressNftTable, "iif tailscale0") {
		t.Error("iif resolves the interface index at load time and fails before tailscale0 exists")
	}

	head, _, _ := strings.Cut(WatchdogScript, "\"--ingress-only\" ]]; then\n  exit 0")
	if strings.Contains(head, "ip link") || strings.Contains(head, "wait-online") {
		t.Error("the ingress block must not wait for the tailscale0 interface")
	}
}

// The bastion's own connections to its tailnet address never pass
// prerouting, so without an output rule the bastion cannot reach the
// bloc's names once they resolve to it. The rule matches the tailnet's
// range and a local address, which is the bastion's own tailnet address
// alone, so the table needs no address that only tailscale knows at boot.
func TestIngressNftTable_ForwardsTheBastionsOwnTailnetTraffic(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		"type nat hook output priority dstnat; policy accept;",
		"ip daddr 100.64.0.0/10 fib daddr type local tcp dport { $ing_ports } dnat to $ing_origin",
	} {
		if !strings.Contains(IngressNftTable, want) {
			t.Errorf("IngressNftTable is missing %q:\n%s", want, IngressNftTable)
		}
	}

	if strings.Contains(IngressNftTable, "$ing_self") || strings.Contains(IngressNftTable, `oifname "tailscale0"`) {
		t.Errorf("the output rule must not depend on the tailnet address or route:\n%s", IngressNftTable)
	}
}

type ingressRun struct {
	err   error
	out   string
	calls string
	table string
}

// runIngressOnly runs script with --ingress-only under fake dmidecode, nft,
// logger, systemctl, and tailscale. The tailscale fakes record the call and
// fail, so any reach into the health logic shows in the log.
func runIngressOnly(t *testing.T, script string, mark map[string]string) ingressRun {
	t.Helper()

	return runIngressOnlyWith(t, script, mark, nil)
}

// runIngressOnlyWith is runIngressOnly with extra or replacement fake commands.
func runIngressOnlyWith(t *testing.T, script string, mark, extra map[string]string) ingressRun {
	t.Helper()

	return runIngressOnlyFiles(t, script, mark, extra, nil)
}

// runIngressOnlyFiles is runIngressOnlyWith with files, by the names mark
// gives them, written before the script runs.
func runIngressOnlyFiles(t *testing.T, script string, mark, extra, files map[string]string) ingressRun {
	t.Helper()

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")

	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}

	record := "#!/bin/bash\necho \"$(basename \"$0\") $*\" >> \"${FAKE_LOG}\"\n"
	fakes := map[string]string{
		"dmidecode":   "#!/bin/bash\ncase \"$2\" in\n  system-family) echo ocfp-bastion ;;\n  system-sku-number) echo '{\"ingress\":{\"origin_ip\":\"10.0.0.9\",\"ports\":[80,443]}}' ;;\nesac\n",
		"nft":         record + "[ \"$1 $2\" = \"-f -\" ] && cat > \"${FAKE_NFT_STATE}\"\n[ \"$1 $2\" = \"list table\" ] && { [ -f \"${FAKE_NFT_STATE}\" ] && cat \"${FAKE_NFT_STATE}\"; exit; }\nexit 0\n",
		"logger":      record,
		"systemctl":   record + "exit 1\n",
		"tailscale":   record + "exit 1\n",
		"cloudflared": record + "exit 1\n",
		"flock":       record,
	}

	for name, body := range extra {
		fakes[name] = body
	}

	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	mark = mapsMerge(mark, map[string]string{IngressLockPath: "ingress.lock"})

	for from, to := range mark {
		script = strings.ReplaceAll(script, from, filepath.Join(dir, to))
	}

	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	path := filepath.Join(dir, "watchdog.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	logFile := filepath.Join(dir, "calls.log")
	state := filepath.Join(dir, "nft-state")
	cmd := exec.Command("/bin/bash", path, "--ingress-only")
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_LOG="+logFile, "FAKE_NFT_STATE="+state)
	out, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(logFile)
	table, _ := os.ReadFile(state)

	return ingressRun{err: err, out: string(out), calls: string(calls), table: string(table)}
}

func mapsMerge(a, b map[string]string) map[string]string {
	out := map[string]string{}

	for k, v := range a {
		out[k] = v
	}

	for k, v := range b {
		out[k] = v
	}

	return out
}

func requireIngressOnlyBehavior(t *testing.T, run ingressRun) {
	t.Helper()

	if run.err != nil {
		t.Fatalf("--ingress-only must exit 0: %v\n%s", run.err, run.out)
	}

	if !strings.Contains(run.table, `iifname "tailscale0" fib daddr type local tcp dport { 80, 443 } dnat to 10.0.0.9`) {
		t.Errorf("the ingress table was not installed:\n%s\ncalls:\n%s", run.table, run.calls)
	}

	if !strings.Contains(run.table, `ip daddr 100.64.0.0/10 fib daddr type local tcp dport { 80, 443 } dnat to 10.0.0.9`) {
		t.Errorf("the ingress table does not forward the bastion's own traffic:\n%s", run.table)
	}

	if lock, nft := strings.Index(run.calls, "flock"), strings.Index(run.calls, "nft "); lock < 0 || nft < lock {
		t.Errorf("the table must be built under the lock, flock at %d, nft at %d:\n%s", lock, nft, run.calls)
	}

	for _, bad := range []string{"tailscale ", "systemctl ", "cloudflared "} {
		if strings.Contains(run.calls, bad) {
			t.Errorf("--ingress-only reached the health logic, saw %q:\n%s", bad, run.calls)
		}
	}
}

func TestWatchdogScript_IngressOnlyBuildsTableAndSkipsTailscale(t *testing.T) {
	t.Parallel()

	requireIngressOnlyBehavior(t, runIngressOnly(t, WatchdogScript, nil))
}

// The cloud watchdog adds a firstboot retry ahead of the ingress block. An
// ingress-only run at boot must not poke firstboot or bootstrap, or touch the
// connector.
func TestCloudWatchdog_IngressOnlyBuildsTableAndSkipsRetriesAndTailscale(t *testing.T) {
	t.Parallel()

	script := cloudWatchdog()
	script = strings.ReplaceAll(script, "cat /etc/ocfp/guest.json", `echo '{"ingress":{"origin_ip":"10.0.0.9","ports":[80,443]}}'`)

	run := runIngressOnly(t, script, map[string]string{"/var/lib/ocfp/firstboot-done": "no-firstboot-marker"})
	requireIngressOnlyBehavior(t, run)
}

// noIngressSKU is a bastion SKU from before the ingress verb derived the
// origin, which names none.
const noIngressSKU = "#!/bin/bash\ncase \"$2\" in\n  system-family) echo ocfp-bastion ;;\n  system-sku-number) echo '{\"hostname\":\"b\"}' ;;\nesac\n"

// A SKU without an origin cannot gain one without re-instancing the
// bastion, so the ingress verb writes the origin it derives from the bloc's
// vault to a file, and the watchdog builds the table from it.
func TestWatchdogScript_IngressOnlyTakesTheOriginFileWithoutASKUOrigin(t *testing.T) {
	t.Parallel()

	origin := map[string]string{"ingress.json": `{"origin_ip":"10.0.0.9","ports":[80,443]}`}
	mark := map[string]string{IngressOriginPath: "ingress.json"}

	t.Run("pve", func(t *testing.T) {
		t.Parallel()

		requireIngressOnlyBehavior(t, runIngressOnlyFiles(t, WatchdogScript, mark, map[string]string{"dmidecode": noIngressSKU}, origin))
	})

	t.Run("cloud", func(t *testing.T) {
		t.Parallel()

		script := strings.ReplaceAll(cloudWatchdog(), "cat /etc/ocfp/guest.json", `echo '{"hostname":"b"}'`)
		requireIngressOnlyBehavior(t, runIngressOnlyFiles(t, script, mapsMerge(mark, map[string]string{"/var/lib/ocfp/firstboot-done": "no-firstboot-marker"}), nil, origin))
	})
}

// The SKU's origin wins over the file's, and a file that names no IPv4
// origin or ports builds nothing from it.
func TestWatchdogScript_IngressOnlyKeepsTheSKUOriginAndRefusesABadFile(t *testing.T) {
	t.Parallel()

	mark := map[string]string{IngressOriginPath: "ingress.json"}

	run := runIngressOnlyFiles(t, WatchdogScript, mark, nil, map[string]string{"ingress.json": `{"origin_ip":"10.0.0.77"}`})
	if !strings.Contains(run.table, "dnat to 10.0.0.9\n") || strings.Contains(run.table, "10.0.0.77") {
		t.Errorf("the file's origin overrode the SKU's:\n%s", run.table)
	}

	for name, body := range map[string]string{
		"a name":       `{"origin_ip":"haproxy.example"}`,
		"a rule":       `{"origin_ip":"10.0.0.9; flush ruleset"}`,
		"a bad port":   `{"origin_ip":"10.0.0.9","ports":["80 } accept"]}`,
		"not json":     `origin`,
		"no origin_ip": `{}`,
	} {
		run := runIngressOnlyFiles(t, WatchdogScript, mark, map[string]string{"dmidecode": noIngressSKU}, map[string]string{"ingress.json": body})
		if run.table != "" {
			t.Errorf("%s: built a table from a bad origin file:\n%s", name, run.table)
		}

		if run.err == nil {
			t.Errorf("%s: a configured origin that builds no table must fail the ingress-only run", name)
		}
	}
}

func renderedUserData(t *testing.T, req *cpi.InstanceRequest) string {
	t.Helper()

	data, err := Render("aws", req)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := base64.StdEncoding.DecodeString(strings.Split(data, "'")[1])
	if err != nil {
		t.Fatal(err)
	}

	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}

	body, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

func TestCloudUserData_InstallsAndEnablesIngressUnit(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]*cpi.InstanceRequest{
		"without data disk": {},
		"with data disk":    {DataDisk: &cpi.DataDiskSpec{Serial: "ocfpdata", Filesystem: "ext4", Mountpoint: "/data", HomeDir: "/home/ubuntu", User: "ubuntu"}},
	} {
		script := renderedUserData(t, req)

		if !strings.Contains(script, "cat > /etc/systemd/system/ocfp-ingress.service") {
			t.Errorf("%s: user-data does not install ocfp-ingress.service", name)
		}

		if !strings.Contains(script, ingressOnlyExec) {
			t.Errorf("%s: installed unit does not run the watchdog in ingress-only mode", name)
		}

		enable := script[strings.Index(script, "systemctl enable ocfp-"):]
		enable, _, _ = strings.Cut(enable, "\n")

		if !strings.Contains(enable, "ocfp-ingress.service") {
			t.Errorf("%s: ocfp-ingress.service is not enabled: %s", name, enable)
		}

		if !strings.Contains(enable, "ocfp-tailscale-watchdog.timer") {
			t.Errorf("%s: the watchdog timer must stay enabled: %s", name, enable)
		}
	}
}

// A data disk reaches the ingress unit through the same drop-in the watchdog
// gets, so the scripts see the mounted home and the same jq.
func TestCloudUserData_IngressUnitWaitsForDataset(t *testing.T) {
	t.Parallel()

	script := renderedUserData(t, &cpi.InstanceRequest{DataDisk: &cpi.DataDiskSpec{Serial: "ocfpdata", Filesystem: "ext4", Mountpoint: "/data", HomeDir: "/home/ubuntu", User: "ubuntu"}})

	if !strings.Contains(script, "/etc/systemd/system/ocfp-ingress.service.d/ocfp-dataset.conf") {
		t.Error("the ingress unit gets no dataset drop-in on a bastion with a data disk")
	}
}

func TestWatchdogTimer_IsUnchanged(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"OnBootSec=2min", "OnUnitActiveSec=5min", "Persistent=true"} {
		if !strings.Contains(WatchdogTimer, want) {
			t.Errorf("the watchdog timer lost %q", want)
		}
	}
}
