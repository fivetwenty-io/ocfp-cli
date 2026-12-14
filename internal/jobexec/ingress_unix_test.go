//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/guestboot"
)

const (
	testIngressTailnetIP = "100.64.0.7"
	testIngressHAProxy   = "192.0.2.97"
	testIngressToken     = "cf-token-Zq7Wm2Kx9Lp4"
	testIngressBase      = "y.example.org"
	testIngressAPI       = "api.system.y.example.org"
	testIngressCFServer  = "ana.ns.cloudflare.test"
	testIngressNSServer  = "ns2.example.org"
)

// testIngressTable is the bastion's ocfp_ingress table as nft lists it.
const testIngressTable = `table ip ocfp_ingress {
	chain prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		iifname "tailscale0" fib daddr type local tcp dport { 80, 443 } dnat to ` + testIngressHAProxy + `
	}
	chain output {
		type nat hook output priority dstnat; policy accept;
		ip daddr 100.64.0.0/10 fib daddr type local tcp dport { 80, 443 } dnat to ` + testIngressHAProxy + `
	}
}`

// ingressTestVault is a bloc vault with what the ingress verb reads.
type ingressTestVault map[string]map[string]any

func (v ingressTestVault) GetAll(p string) (map[string]any, error) {
	m, ok := v[strings.TrimPrefix(p, "secret/config/"+testBlocBloc+"/")]
	if !ok {
		return nil, errors.New("not found")
	}

	return m, nil
}

// ingressTestDNS is Cloudflare's DNS, which records what was written.
type ingressTestDNS struct {
	mu      sync.Mutex
	err     error
	upserts []string
}

func (d *ingressTestDNS) ResolveAccountAndZone(context.Context, string) (string, string, error) {
	return "acct", "zone-id", nil
}

func (d *ingressTestDNS) UpsertA(_ context.Context, _, name, ip string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.upserts = append(d.upserts, name+" "+ip)

	return d.err
}

// ingressFake is the verb against a state home, bloc config, vault,
// Cloudflare, tailnet, bastion table, resolver, and CF API of the test's
// own.
type ingressFake struct {
	s     ingressReconcile
	state string
	cfg   *config.Config
	v     ingressTestVault
	dns   *ingressTestDNS

	mu        sync.Mutex
	status    string
	tables    []string
	rebuilds  int
	rebuildOK bool
	answers   map[string][]string
	tokens    []string
	api       int

	// cfServers are the nameservers Cloudflare assigns the zone, and
	// nsServers those an NS lookup of it finds; cfErr and nsErr fail
	// those reads. zones are the zones the two were asked about.
	cfServers []string
	nsServers []string
	cfErr     error
	nsErr     error
	zones     []string

	// asked is each nameserver and name the verify asked, as "server
	// name". stale holds the answers a nameserver gives in place of
	// answers, and down the nameservers that cannot be reached.
	asked []string
	stale map[string]map[string][]string
	down  map[string]bool

	// forwards counts the checks that reach the CF API through the
	// bastion's tailnet address, and forwardFails makes them fail.
	// lateForward is set when one ran after a record was written.
	forwards     int
	forwardFails bool
	lateForward  bool

	// files are the bastion's installed files by path, installs the
	// paths and modes the run installed, in order, and reloads the times
	// it reloaded systemd. installFails makes every install fail.
	files        map[string]string
	installs     []string
	installFails bool
	reloads      int
}

func ingressFakeWith(t *testing.T) *ingressFake {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != testIngressAPI || r.URL.Path != "/v3/info" {
			http.NotFound(w, r)

			return
		}

		_, _ = w.Write([]byte(`{"name":"","build":"","links":{"self":{"href":"https://` + testIngressAPI + `/v3/info"}}}`))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()

	f := &ingressFake{
		state: filepath.Join(dir, "state"),
		cfg: &config.Config{
			Name:       testBlocBloc,
			Ingress:    &config.IngressConfig{Provider: config.IngressProviderTailscale},
			Cloudflare: &config.CloudflareConfig{Zone: "example.org", Origin: "https://" + testIngressHAProxy + ":443", APITokenVaultPath: "secret/cloudflare:token"},
			FQDNs:      &config.FQDNConfig{Base: testIngressBase},
		},
		v: ingressTestVault{
			"ocf/net/subnets/ocfp-0/reserved-ips": {"haproxy_ip": testIngressHAProxy},
			"ocf/fqdns":                           {"system": "system." + testIngressBase},
		},
		dns:       &ingressTestDNS{},
		status:    `{"Self":{"HostName":"ocfp-lab-y-bastion","TailscaleIPs":["` + testIngressTailnetIP + `","fd7a:115c::7"]}}`,
		tables:    []string{testIngressTable},
		rebuildOK: true,
		files: map[string]string{
			guestboot.WatchdogPath:      guestboot.WatchdogScript,
			guestboot.IngressUnitPath:   guestboot.IngressService,
			guestboot.IngressOriginPath: guestboot.IngressOriginFile(testIngressHAProxy),
		},
		answers: map[string][]string{
			testIngressBase: {testIngressTailnetIP},
			testIngressAPI:  {testIngressTailnetIP},
		},
		cfServers: []string{testIngressCFServer},
		nsServers: []string{"ANA.ns.cloudflare.test.", testIngressNSServer + "."},
	}

	cfGate := filepath.Join(f.state, cfState, testBlocBloc+"-ocf")
	must(t, os.MkdirAll(cfGate, 0o700))
	must(t, os.WriteFile(filepath.Join(cfGate, "gate-passed"), []byte("x\n"), 0o600))

	addr := srv.Listener.Addr().String()

	f.s = ingressReconcile{
		stateHome: f.state,
		bloc:      func() (string, error) { return testBlocBloc, nil },
		config:    func(string) (*config.Config, error) { return f.cfg, nil },
		vault:     func(string) (blocenv.VaultReader, error) { return f.v, nil },
		token: func(_ string, cfg *config.Config) string {
			f.tokens = append(f.tokens, cfg.Cloudflare.APITokenVaultPath)

			return testIngressToken
		},
		tailnet: func(context.Context) ([]byte, error) {
			if f.status == "" {
				return nil, errors.New("tailscaled is not running")
			}

			return []byte(f.status), nil
		},
		dns: func(token string) bootstrap.IngressDNS {
			if token != testIngressToken {
				t.Errorf("the Cloudflare client got another token")
			}

			return f.dns
		},
		table: func(context.Context) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if len(f.tables) == 0 {
				return "", errors.New("no such table")
			}

			table := f.tables[0]
			if len(f.tables) > 1 {
				f.tables = f.tables[1:]
			}

			if table == "" {
				return "", errors.New("no such table")
			}

			return table, nil
		},
		readFile: func(_ context.Context, p string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			content, ok := f.files[p]
			if !ok {
				return "", errors.New("cat: no such file")
			}

			return content, nil
		},
		installFile: func(_ context.Context, p, mode, content string) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			if f.installFails {
				return errors.New("sudo: a password is required")
			}

			f.files[p] = content
			f.installs = append(f.installs, p+" "+mode)

			return nil
		},
		reload: func(context.Context) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.reloads++

			return nil
		},
		rebuild: func(context.Context) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.rebuilds++
			if !f.rebuildOK {
				return errors.New("sudo: a password is required")
			}

			return nil
		},
		zoneServers: func(_ context.Context, token, zone string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			if token != testIngressToken {
				t.Errorf("the nameserver read got another token")
			}

			f.zones = append(f.zones, "cloudflare "+zone)

			return f.cfServers, f.cfErr
		},
		nameservers: func(_ context.Context, zone string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.zones = append(f.zones, "ns "+zone)

			return f.nsServers, f.nsErr
		},
		lookup: func(_ context.Context, server, host string) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.asked = append(f.asked, server+" "+host)

			if f.down[server] {
				return nil, &net.DNSError{Err: "i/o timeout", Name: host, Server: server, IsTimeout: true}
			}

			answers := f.answers
			if s, ok := f.stale[server]; ok {
				answers = s
			}

			a, ok := answers[host]
			if !ok {
				return nil, &net.DNSError{Err: "no such host", Name: host, Server: server, IsNotFound: true}
			}

			return a, nil
		},
		dial: func(ctx context.Context, network, a string) (net.Conn, error) {
			f.mu.Lock()
			defer f.mu.Unlock()

			switch a {
			case net.JoinHostPort(testIngressHAProxy, "443"):
				f.api++
			case net.JoinHostPort(testIngressTailnetIP, "443"):
				f.forwards++
				f.lateForward = f.lateForward || len(f.dns.upserts) > 0

				if f.forwardFails {
					return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
				}
			default:
				t.Errorf("the API check dialed %s", a)
			}

			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, addr)
		},
		resolveTries: 3,
		resolvePause: time.Millisecond,
	}

	return f
}

func runIngress(t *testing.T, f *ingressFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbIngressReconcile, code, err)
	}

	if bytes.Contains(buf.Bytes(), []byte(testIngressToken)) {
		t.Errorf("the job's records hold the Cloudflare token: %q", buf.String())
	}

	return code, mgmtRecordsOf(t, buf)
}

func (f *ingressFake) gated() bool {
	return exists(filepath.Join(f.state, ingressState, testBlocBloc), "gate-passed")
}

func TestIngressVerbIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbIngressReconcile]
	if !ok || v.cancelBudget != ingressBudget || v.run == nil {
		t.Errorf("verb %s is %+v, %v", verbIngressReconcile, v, ok)
	}
}

func TestIngressReconcilePointsTheRecordsAtTheBastion(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)

	code, got := runIngress(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "preflight", "reconcile", "verify"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q", got.steps())
	}

	if want := []string{testIngressBase + " " + testIngressTailnetIP, "*." + testIngressBase + " " + testIngressTailnetIP}; !slices.Equal(f.dns.upserts, want) {
		t.Errorf("records %q", f.dns.upserts)
	}

	if f.rebuilds != 0 {
		t.Errorf("restarted %s %d times over a table that forwards", ingressService, f.rebuilds)
	}

	if f.api != 1 {
		t.Errorf("the API check dialed HAProxy %d times", f.api)
	}

	if !slices.Equal(f.tokens, []string{"secret/cloudflare:token"}) {
		t.Errorf("token resolved from %q", f.tokens)
	}

	if !f.gated() {
		t.Error("no gate marker")
	}

	// A rerun converges on the same records, since the verb destroys nothing.
	code, got = runIngress(t, f)
	if code != 0 || !f.gated() {
		t.Fatalf("the rerun exit code %d: %q", code, got.logs)
	}
}

func TestIngressDerivesAnUnsetOriginFromHAProxy(t *testing.T) {
	t.Parallel()

	for name, origin := range map[string]string{"unset": "", "blank": " ", "same host": testIngressHAProxy + ":443"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			f.cfg.Cloudflare.Origin = origin

			code, got := runIngress(t, f)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			if f.api != 1 || !f.gated() {
				t.Errorf("the API check dialed HAProxy %d times, gated %v", f.api, f.gated())
			}
		})
	}
}

// A bloc config without fqdns.base takes the base that vault populate
// recorded with the ocf plane's fqdns.
func TestIngressDerivesAnUnsetBaseFromVault(t *testing.T) {
	t.Parallel()

	for name, fqdns := range map[string]*config.FQDNConfig{"no fqdns": nil, "blank base": {Base: " "}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			f.cfg.FQDNs = fqdns
			f.v["ocf/fqdns"]["base"] = testIngressBase

			code, got := runIngress(t, f)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			if want := []string{testIngressBase + " " + testIngressTailnetIP, "*." + testIngressBase + " " + testIngressTailnetIP}; !slices.Equal(f.dns.upserts, want) {
				t.Errorf("records %q", f.dns.upserts)
			}
		})
	}
}

func TestIngressRebuildsAMissingForwardingTable(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)
	f.tables = []string{strings.ReplaceAll(testIngressTable, "fib daddr type local ", ""), testIngressTable}

	code, got := runIngress(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if f.rebuilds != 1 || !strings.Contains(got.finished(ingressStepReconcile).Message, "rebuilt") {
		t.Errorf("rebuilds %d, reconcile said %q", f.rebuilds, got.finished(ingressStepReconcile).Message)
	}
}

func TestIngressRefusesATableItCannotRebuild(t *testing.T) {
	t.Parallel()

	t.Run("restart refused", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.tables = nil
		f.rebuildOK = false

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepReconcile, blocenv.CodeIngressReconcileFailed)

		if f.gated() {
			t.Error("a failed reconcile left a gate marker")
		}
	})

	t.Run("still stale", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.tables = []string{strings.ReplaceAll(testIngressTable, testIngressHAProxy, "198.51.100.9")}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepReconcile, blocenv.CodeIngressReconcileFailed)

		if f.rebuilds != 1 {
			t.Errorf("rebuilds %d", f.rebuilds)
		}
	})
}

// The bastion must forward before any record points the bloc's names at
// it, so a forward that fails leaves public DNS as it was.
func TestIngressChecksForwardingBeforeCloudflare(t *testing.T) {
	t.Parallel()

	t.Run("forwards", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)

		code, got := runIngress(t, f)
		if code != 0 {
			t.Fatalf("exit code %d: %q", code, got.logs)
		}

		if f.forwards != 1 || f.lateForward {
			t.Errorf("reached the CF API through the tailnet address %d times, after a record %v", f.forwards, f.lateForward)
		}
	})

	for name, broken := range map[string]func(*ingressFake){
		"no table": func(f *ingressFake) { f.tables, f.rebuildOK = nil, false },
		"a stale table": func(f *ingressFake) {
			f.tables = []string{strings.ReplaceAll(testIngressTable, "hook output", "hook input")}
		},
		"no connect": func(f *ingressFake) { f.forwardFails = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			broken(f)

			code, got := runIngress(t, f)
			wantRefused(t, code, got, ingressStepReconcile, blocenv.CodeIngressReconcileFailed)

			if len(f.dns.upserts) != 0 || f.gated() {
				t.Errorf("a failed forward wrote records %q, gated %v", f.dns.upserts, f.gated())
			}
		})
	}
}

// A bastion whose SKU names no origin, or whose watchdog predates the
// ingress-only unit, gets the boot path's watchdog and unit and an origin
// file from the bloc's vault, so its forwarding is built now and after
// each reboot.
func TestIngressInstallsForwardingTheBootPathBuilds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		watchdog string
		want     string
	}{
		"pve":   {"#!/bin/bash\n# ocfp-tailscale-watchdog v3\ndmidecode -s system-sku-number\n", guestboot.WatchdogScript},
		"cloud": {"#!/bin/bash\n# ocfp-tailscale-watchdog v3\ncat /etc/ocfp/guest.json\n", guestboot.IngressFiles(true)[0].Content},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			f.files = map[string]string{guestboot.WatchdogPath: tc.watchdog}
			f.tables = []string{"", testIngressTable}

			code, got := runIngress(t, f)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			want := []string{guestboot.WatchdogPath + " 0755", guestboot.IngressUnitPath + " 0644", guestboot.IngressOriginPath + " 0600"}
			if !slices.Equal(f.installs, want) {
				t.Errorf("installed %q, want %q", f.installs, want)
			}

			if f.files[guestboot.WatchdogPath] != tc.want || f.files[guestboot.IngressUnitPath] != guestboot.IngressService {
				t.Error("the installed watchdog or unit is not the boot path's")
			}

			if f.files[guestboot.IngressOriginPath] != guestboot.IngressOriginFile(testIngressHAProxy) {
				t.Errorf("the origin file is %q", f.files[guestboot.IngressOriginPath])
			}

			if f.reloads != 1 || f.rebuilds != 1 || len(f.dns.upserts) != 2 {
				t.Errorf("reloads %d, rebuilds %d, records %q", f.reloads, f.rebuilds, f.dns.upserts)
			}

			// A rerun finds every file current and installs nothing.
			f.installs, f.reloads = nil, 0

			code, got = runIngress(t, f)
			if code != 0 || len(f.installs) != 0 || f.reloads != 0 {
				t.Errorf("the rerun exit code %d installed %q and reloaded %d times: %q", code, f.installs, f.reloads, got.logs)
			}
		})
	}
}

// A bastion whose files the run cannot read or write refuses before any
// record is written.
func TestIngressRefusesForwardingItCannotInstall(t *testing.T) {
	t.Parallel()

	for name, broken := range map[string]func(*ingressFake){
		"no watchdog":    func(f *ingressFake) { delete(f.files, guestboot.WatchdogPath) },
		"install denied": func(f *ingressFake) { delete(f.files, guestboot.IngressOriginPath); f.installFails = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			broken(f)

			code, got := runIngress(t, f)
			wantRefused(t, code, got, ingressStepReconcile, blocenv.CodeIngressReconcileFailed)

			if len(f.dns.upserts) != 0 || f.rebuilds != 0 {
				t.Errorf("records %q, rebuilds %d", f.dns.upserts, f.rebuilds)
			}
		})
	}
}

func TestIngressRefusesRecordsCloudflareRefuses(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)
	f.dns.err = errors.New("Authentication error")

	code, got := runIngress(t, f)
	wantRefused(t, code, got, ingressStepReconcile, blocenv.CodeIngressReconcileFailed)
}

func TestIngressRefusesAProviderItDoesNotReconcile(t *testing.T) {
	t.Parallel()

	for name, ing := range map[string]*config.IngressConfig{"cloudflared": {Provider: config.IngressProviderCloudflared}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			f.cfg.Ingress = ing

			code, got := runIngress(t, f)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeIngressProviderUnsupported)

			if len(f.dns.upserts) != 0 {
				t.Errorf("wrote records %q", f.dns.upserts)
			}
		})
	}
}

func TestIngressRefusesAnIncompleteConfig(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*ingressFake){
		"no zone":    func(f *ingressFake) { f.cfg.Cloudflare.Zone = "" },
		"no base":    func(f *ingressFake) { f.cfg.FQDNs = nil },
		"no haproxy": func(f *ingressFake) { delete(f.v, "ocf/net/subnets/ocfp-0/reserved-ips") },
		"no system":  func(f *ingressFake) { f.v["ocf/fqdns"] = map[string]any{} },
		"origin elsewhere": func(f *ingressFake) {
			f.cfg.Cloudflare.Origin = "https://198.51.100.9:443"
		},
		"system outside base": func(f *ingressFake) { f.v["ocf/fqdns"] = map[string]any{"system": "system.z.example.org"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			edit(f)

			code, got := runIngress(t, f)
			wantRefused(t, code, got, blocStepRender, blocenv.CodeIngressConfigMissing)
		})
	}
}

func TestIngressPreflightChecksWhatTheReconcileNeeds(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*testing.T, *ingressFake){
		"cf not gated": func(t *testing.T, f *ingressFake) {
			t.Helper()
			must(t, os.Remove(filepath.Join(f.state, cfState, testBlocBloc+"-ocf", "gate-passed")))
		},
		"no token": func(_ *testing.T, f *ingressFake) {
			f.s.token = func(string, *config.Config) string { return "" }
		},
		"no tailscale":       func(_ *testing.T, f *ingressFake) { f.status = "" },
		"no tailnet address": func(_ *testing.T, f *ingressFake) { f.status = `{"Self":{"TailscaleIPs":["fd7a:115c::7"]}}` },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ingressFakeWith(t)
			edit(t, f)

			code, got := runIngress(t, f)
			wantRefused(t, code, got, blocStepPreflight, blocenv.CodeIngressPreflightFailed)
		})
	}
}

func TestIngressRefusesWhileAnotherRunHoldsTheLock(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)
	dir := filepath.Join(f.state, ingressState, testBlocBloc)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)

	t.Cleanup(func() { _ = held.Close() })
	must(t, lockOut(held))

	code, got := runIngress(t, f)
	wantRefused(t, code, got, blocStepPreflight, blocenv.CodeIngressBusy)
}

func TestIngressVerifyChecksTheRecordsAndTheAPI(t *testing.T) {
	t.Parallel()

	t.Run("wrong address", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.answers[testIngressAPI] = []string{"100.64.0.99"}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)

		if f.gated() {
			t.Error("a failed verify left a gate marker")
		}
	})

	t.Run("not found", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		delete(f.answers, testIngressBase)

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)
	})

	t.Run("resolves late", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		lookup := f.s.lookup
		tries := 0
		f.s.lookup = func(ctx context.Context, server, host string) ([]string, error) {
			if host == testIngressAPI {
				tries++
				if tries < 3 {
					return nil, &net.DNSError{Err: "no such host", Name: host, Server: server, IsNotFound: true}
				}
			}

			return lookup(ctx, server, host)
		}

		code, got := runIngress(t, f)
		if code != 0 {
			t.Fatalf("exit code %d: %q", code, got.logs)
		}
	})

	// One authoritative nameserver still answers with an old address, as
	// a public resolver that asks it would.
	t.Run("stale nameserver", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.stale = map[string]map[string][]string{
			testIngressNSServer: {testIngressBase: {"100.64.0.99"}, testIngressAPI: {testIngressTailnetIP}},
		}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)
	})

	// A nameserver this host cannot reach says nothing about the record,
	// so the others decide.
	t.Run("unreachable nameserver", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.down = map[string]bool{testIngressNSServer: true}

		code, got := runIngress(t, f)
		if code != 0 {
			t.Fatalf("exit code %d: %q", code, got.logs)
		}
	})

	t.Run("every nameserver unreachable", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.down = map[string]bool{testIngressCFServer: true, testIngressNSServer: true}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)
	})

	t.Run("no nameservers", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.cfErr = errors.New("cloudflare: zone not found")
		f.nsErr = &net.DNSError{Err: "no such host", Name: "example.org", IsNotFound: true}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)

		if !strings.Contains(strings.Join(got.logs, "\n"), "nameservers") {
			t.Errorf("the refusal does not say that the zone's nameservers were not found: %q", got.logs)
		}

		if len(f.asked) != 0 {
			t.Errorf("asked %q with no nameservers found", f.asked)
		}
	})

	// The NS lookup fails at first, and Cloudflare's own nameservers
	// carry the check until it answers.
	t.Run("nameservers found by one source", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		f.nsErr = errors.New("i/o timeout")

		code, got := runIngress(t, f)
		if code != 0 {
			t.Fatalf("exit code %d: %q", code, got.logs)
		}
	})

	// The API goes down after the reconcile step reached it through the
	// bastion's tailnet address.
	t.Run("api down", func(t *testing.T) {
		t.Parallel()

		f := ingressFakeWith(t)
		dial := f.s.dial
		f.s.dial = func(ctx context.Context, network, a string) (net.Conn, error) {
			if a == net.JoinHostPort(testIngressHAProxy, "443") {
				return nil, errors.New("connection refused")
			}

			return dial(ctx, network, a)
		}

		code, got := runIngress(t, f)
		wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)
	})
}

// TestIngressVerifyAsksTheZonesNameservers checks that the verify step
// asks the zone's authoritative nameservers, both those Cloudflare
// assigns it and those an NS lookup finds, rather than this host's
// recursive resolver, whose cache can hold a negative answer from before
// the reconcile wrote the records.
func TestIngressVerifyAsksTheZonesNameservers(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)

	code, got := runIngress(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	slices.Sort(f.zones)

	if want := []string{"cloudflare example.org", "ns example.org"}; !slices.Equal(f.zones, want) {
		t.Errorf("read the nameservers of %q", f.zones)
	}

	want := []string{
		testIngressCFServer + " " + testIngressBase,
		testIngressNSServer + " " + testIngressBase,
		testIngressCFServer + " " + testIngressAPI,
		testIngressNSServer + " " + testIngressAPI,
	}
	if !slices.Equal(f.asked, want) {
		t.Errorf("asked %q, want %q", f.asked, want)
	}

	logs := strings.Join(got.logs, "\n")
	if !strings.Contains(logs, testIngressCFServer) || !strings.Contains(logs, testIngressNSServer) {
		t.Errorf("the job's output does not name the nameservers it asked: %q", got.logs)
	}
}

func TestIngressFailedRunClearsAnEarlierGate(t *testing.T) {
	t.Parallel()

	f := ingressFakeWith(t)

	code, got := runIngress(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	f.answers[testIngressBase] = []string{"100.64.0.99"}

	code, got = runIngress(t, f)
	wantRefused(t, code, got, ingressStepVerify, blocenv.CodeIngressVerifyFailed)

	if f.gated() {
		t.Error("the gate marker outlived a failed verify")
	}
}

// TestIngressFilesNameNoClosedProduct keeps the closed product's name out
// of the ingress verb's files.
func TestIngressFilesNameNoClosedProduct(t *testing.T) {
	t.Parallel()

	closed := "cos" + "mos"

	for _, name := range []string{"ingress.go", "ingress_unix_test.go", "ingressdns_test.go", "../blocenv/codes_ingress.go"} {
		data, err := os.ReadFile(name) //nolint:gosec // the package's own files
		must(t, err)

		if strings.Contains(strings.ToLower(string(data)), closed) {
			t.Errorf("%s names the closed product", name)
		}
	}
}
