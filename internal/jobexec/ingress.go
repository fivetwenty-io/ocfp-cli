package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/bootstrap"
	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/guestboot"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbIngressReconcile reconciles the bloc's ingress from the bastion: the
// DNS records that point the bloc's names at it, and its forwarding of
// them to Cloud Foundry's HAProxy.
const verbIngressReconcile = "ingress.reconcile"

// ingressState is the directory under ocfp's state home that holds each
// bloc's ingress lock and its gate marker.
const ingressState = "ingress"

// ingressBudget is how long the verb has to stop once a cancel arrives.
// It runs no genesis, and each call it makes is short.
const ingressBudget = 30 * time.Second

// The steps the ingress verb runs after render and preflight.
const (
	ingressStepReconcile = "reconcile"
	ingressStepVerify    = "verify"
)

// How often, and how far apart, the verify step asks the zone's
// nameservers for a record before it calls the record wrong. They answer
// from the records Cloudflare holds, which reach all of them within
// seconds of a write.
const (
	ingressResolveTries = 36
	ingressResolvePause = 5 * time.Second
)

// ingressAskTimeout bounds one question to one nameserver, so a server
// this host cannot reach costs one try a few seconds and no more.
const ingressAskTimeout = 5 * time.Second

// ingressService is the systemd unit that rebuilds the bastion's
// forwarding table from the bastion's SKU, or from the origin file when
// the SKU names no origin.
const ingressService = "ocfp-ingress.service"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbIngressReconcile, cancelBudget: ingressBudget, run: runIngressReconcile})

// ingressReconcile is the verb, with what it reads from its host made
// explicit.
type ingressReconcile struct {
	// stateHome is ocfp's state home on the bastion.
	stateHome string

	// bloc is the bloc this host serves.
	bloc func() (string, error)

	// config loads the bloc config.
	config func(bloc string) (*config.Config, error)

	// vault reads the bloc's vault.
	vault func(bloc string) (blocenv.VaultReader, error)

	// token resolves the Cloudflare API token of the bloc config.
	token func(bloc string, cfg *config.Config) string

	// tailnet is `tailscale status --json` on this host.
	tailnet func(ctx context.Context) ([]byte, error)

	// dns is the Cloudflare client for token.
	dns func(token string) bootstrap.IngressDNS

	// table lists the bastion's ocfp_ingress nftables table, and rebuild
	// restarts the unit that builds it.
	table   func(ctx context.Context) (string, error)
	rebuild func(ctx context.Context) error

	// readFile reads a file on the bastion, installFile writes one with
	// mode in its place, and reload has systemd load and enable the
	// ingress unit after its file changed.
	readFile    func(ctx context.Context, path string) (string, error)
	installFile func(ctx context.Context, path, mode, content string) error
	reload      func(ctx context.Context) error

	// zoneServers reads with token the nameservers Cloudflare assigns a
	// zone, and nameservers finds a zone's nameservers by an NS lookup
	// through this host's resolver.
	zoneServers func(ctx context.Context, token, zone string) ([]string, error)
	nameservers func(ctx context.Context, zone string) ([]string, error)

	// lookup asks the nameserver server, and no other, for a name's
	// addresses.
	lookup func(ctx context.Context, server, host string) ([]string, error)

	// dial opens connections to HAProxy.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// resolveTries and resolvePause bound the verify step's DNS checks.
	resolveTries int
	resolvePause time.Duration
}

// ingressRun is one run of the verb.
type ingressRun struct {
	*blocRun

	s ingressReconcile

	// bloc and cfg are the bloc and its config, and provider its ingress
	// provider.
	bloc     string
	cfg      *config.Config
	provider string

	// ing is the tailscale ingress the bloc config names, haproxy the
	// static the topology reserves for HAProxy, and system CF's system
	// domain.
	ing     bootstrap.TailscaleIngress
	haproxy string
	system  string

	// token is the Cloudflare API token, and ip the bastion's tailnet
	// address.
	token string
	ip    string

	// servers are the zone's authoritative nameservers, which the verify
	// step asks for each record.
	servers []string
}

// runIngressReconcile reconciles the ingress of the bloc of the host it
// runs on. It takes no arguments: the bloc comes from the host's
// enrollment, and the ingress from the bloc config and vault.
func runIngressReconcile(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostIngressReconcile().run(ctx, j)
}

// run runs the verb's steps: render, preflight, reconcile, and verify.
func (s ingressReconcile) run(ctx context.Context, j Job) (int, error) {
	x := &ingressRun{blocRun: newBlocRun(blocDeploy{}, blocKind{verb: verbIngressReconcile, state: ingressState}, j), s: s}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(blocenv.CodeIngressConfigMissing, x.render)},
		{blocStepPreflight, codedStep(blocenv.CodeIngressPreflightFailed, x.preflight)},
		{ingressStepReconcile, codedStep(blocenv.CodeIngressReconcileFailed, x.reconcile)},
		{ingressStepVerify, codedStep(blocenv.CodeIngressVerifyFailed, x.verify)},
	})
}

// apiHost is the CF API's name, which the wildcard record covers.
func (x *ingressRun) apiHost() string { return "api." + x.system }

// render reads the bloc's ingress from the bloc config, and HAProxy's
// static and the system domain from the bloc's vault. HAProxy's static is
// the ingress's origin when the bloc config sets none, and the base that
// vault populate recorded with the ocf plane's fqdns is its fqdns.base.
func (x *ingressRun) render(context.Context) (string, int, error) {
	bloc, err := x.s.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	x.bloc = bloc
	x.state = filepath.Join(x.s.stateHome, ingressState, bloc)

	x.cfg, err = x.s.config(bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc config of %s cannot be loaded", bloc)
	}

	x.provider = config.ResolveIngressProvider(x.cfg)
	if x.provider != config.IngressProviderTailscale {
		return "the bloc's ingress provider is " + providerName(x.provider), 0, nil
	}

	v, err := x.s.vault(bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the vault of bloc %s cannot be reached with the host's credentials", bloc))
	}

	ocf := path.Join(vault.SecretPrefix, vault.ConfigPrefix, bloc, vault.OCFEnvType)

	x.haproxy, err = vaultValue(v, path.Join(ocf, "net", "subnets", blocenv.OCFSubnet, "reserved-ips"), "haproxy_ip")
	if err == nil {
		x.system, err = vaultValue(v, path.Join(ocf, "fqdns"), "system")
	}

	if err != nil {
		return "", 0, err
	}

	cfg, err := withVaultBase(x.cfg, v, path.Join(ocf, "fqdns"))
	if err != nil {
		return "", 0, err
	}

	x.ing, err = bootstrap.TailscaleIngressOf(cfg)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc config's tailscale ingress is incomplete: %s", strings.TrimPrefix(err.Error(), bootstrap.ErrIngressConfig.Error()+": "))
	}

	// The bastion may forward the bloc's names to HAProxy alone, so an
	// unset cloudflare.origin is HAProxy's static, and one that is set
	// must name it.
	if x.ing.Origin == "" {
		x.ing.Origin = x.haproxy
	}

	if x.ing.Origin != x.haproxy {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "cloudflare.origin names a host other than the static the topology reserves for HAProxy, so the bastion would forward the bloc's names elsewhere")
	}

	if !strings.HasSuffix(x.system, "."+x.ing.Base) {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the system domain %s is not under fqdns.base %s, so the ingress wildcard does not cover the CF API", x.system, x.ing.Base)
	}

	return fmt.Sprintf("the bloc's ingress provider is tailscale, and its records are %s in the zone %s", strings.Join(x.ing.Records(), " and "), x.ing.Zone), 0, nil
}

// withVaultBase is cfg, with the base at fqdns in v as its fqdns.base
// when cfg sets none. Vault populate writes the base it derived the ocf
// plane's names from there, so the two agree.
func withVaultBase(cfg *config.Config, v blocenv.VaultReader, fqdns string) (*config.Config, error) {
	if cfg.FQDNs != nil && strings.TrimSpace(cfg.FQDNs.Base) != "" {
		return cfg, nil
	}

	base, err := vaultValue(v, fqdns, "base")
	if err != nil {
		return nil, mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "fqdns.base is unset, and the bloc's vault has no base at %s; ocfp vault populate writes it", fqdns)
	}

	out := *cfg
	f := config.FQDNConfig{}

	if cfg.FQDNs != nil {
		f = *cfg.FQDNs
	}

	f.Base = base
	out.FQDNs = &f

	return &out, nil
}

// providerName is how the verb's messages name provider.
func providerName(provider string) string {
	if provider == "" {
		return "none"
	}

	return provider
}

// vaultValue reads the string at key of p in v, and refuses when it is
// missing.
func vaultValue(v blocenv.VaultReader, p, key string) (string, error) {
	m, err := v.GetAll(p)
	if err == nil {
		if s, _ := m[key].(string); strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s), nil
		}
	}

	return "", mgmtenv.Refuse(blocenv.CodeIngressConfigMissing, "the bloc's vault has no %s at %s; ocfp vault populate writes it", key, p)
}

// preflight refuses a provider this verb does not reconcile, claims the
// bloc's ingress, and checks what the reconcile needs: Cloud Foundry
// past its gate, the Cloudflare token, and the bastion's tailnet address.
func (x *ingressRun) preflight(ctx context.Context) (string, int, error) {
	if x.provider != config.IngressProviderTailscale {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressProviderUnsupported, "the bloc's ingress provider is %s, and this verb reconciles the tailscale provider only", providerName(x.provider))
	}

	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	cfGate := filepath.Join(x.s.stateHome, cfState, x.bloc+blocenv.OCFSuffix, "gate-passed")

	gated, err := fileExists(cfGate)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if !gated {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressPreflightFailed, "Cloud Foundry has not passed cf.create's gate on this bloc, and the ingress forwards to it")
	}

	x.token = x.s.token(x.bloc, x.cfg)
	if x.token == "" {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressPreflightFailed, "the Cloudflare API token cannot be resolved from cloudflare.api_token or cloudflare.api_token_vault_path")
	}

	status, err := x.s.tailnet(ctx)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressPreflightFailed, "tailscale cannot report this host's tailnet status: %s", quote(err.Error()))
	}

	x.ip = bootstrap.SelfTailnetIP(status)
	if x.ip == "" {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressPreflightFailed, "this host has no IPv4 tailnet address, and the bastion must be on the tailnet for the records to point at it")
	}

	return "Cloud Foundry passed its gate, the Cloudflare API token resolves, and the bastion's tailnet address is " + x.ip, 0, nil
}

// claim takes the bloc's ingress lock, and removes the gate marker, which
// only a run whose verify passes writes again.
func (x *ingressRun) claim(ctx context.Context) error {
	err := os.MkdirAll(x.state, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the ingress state directory of %s: %w", x.bloc, err))
	}

	f, err := os.OpenFile(filepath.Join(x.state, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the bloc's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the ingress lock of %s: %w", x.bloc, err))
	}

	err = lockServices(ctx, f)
	if err != nil {
		_ = f.Close()

		return mgmtenv.Refuse(blocenv.CodeIngressBusy, "another run of %s for %s holds its lock", verbIngressReconcile, x.bloc)
	}

	x.unlock = func() { unlockClose(f) }

	err = os.Remove(x.gatePassed())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return stepFailed(fmt.Errorf("remove the ingress gate marker of %s: %w", x.bloc, err))
	}

	return nil
}

// reconcile confirms that the bastion forwards the tailnet's web ports to
// HAProxy, repairing its forwarding once when it does not, and that the CF
// API answers through the bastion's tailnet address. Only then does it
// point the bloc's records at the bastion, so a forward that fails leaves
// public DNS as it was.
func (x *ingressRun) reconcile(ctx context.Context) (string, int, error) {
	how, err := x.forwarding(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.reaches(ctx)
	if err != nil {
		return "", 0, err
	}

	err = bootstrap.ReconcileTailscaleRecords(ctx, x.s.dns(x.token), x.ing, x.ip)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "Cloudflare refused the ingress records: %s", quote(err.Error()))
	}

	err = x.j.Log("stdout", fmt.Sprintf("pointed %s at the bastion's tailnet address %s", strings.Join(x.ing.Records(), " and "), x.ip))
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("%s the tailnet's web ports to HAProxy, the CF API answers through the bastion's tailnet address, and %s point at the bastion", how, strings.Join(x.ing.Records(), " and ")), 0, nil
}

// forwarding installs what the bastion builds its forwarding from, then
// confirms that the bastion's table forwards to HAProxy, restarting the
// unit that builds it once when it does not, and says which of the two it
// found.
func (x *ingressRun) forwarding(ctx context.Context) (string, error) {
	err := x.install(ctx)
	if err != nil {
		return "", err
	}

	forwards, err := x.forwards(ctx)
	if err != nil || forwards {
		return "the bastion already forwards", err
	}

	err = x.j.Log("stdout", "the bastion's forwarding table is missing or stale, so the run restarts "+ingressService+" to rebuild it")
	if err != nil {
		return "", err
	}

	err = x.s.rebuild(ctx)
	if err != nil {
		return "", mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "the bastion does not forward the tailnet's web ports to HAProxy, and %s could not be restarted, so the records were left alone: %s", ingressService, quote(err.Error()))
	}

	forwards, err = x.forwards(ctx)
	if err != nil {
		return "", err
	}

	if !forwards {
		return "", mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "the bastion does not forward the tailnet's web ports to HAProxy, even after %s rebuilt its table, so the records were left alone", ingressService)
	}

	return "the run rebuilt the bastion's forwarding, which now forwards", nil
}

// install brings the bastion's watchdog and ingress unit to the boot
// path's, and writes the origin file from HAProxy's static. A bastion
// whose SKU names no origin builds its table from that file, at each boot
// and on each watchdog run, and changing its SKU would re-instance it.
// Only files that differ are written, so a rerun writes nothing.
func (x *ingressRun) install(ctx context.Context) error {
	watchdog, err := x.s.readFile(ctx, guestboot.WatchdogPath)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "the bastion's watchdog cannot be read, so the run cannot tell how the bastion was built, and the records were left alone: %s", quote(err.Error()))
	}

	files := append(guestboot.IngressFiles(guestboot.IsCloudWatchdog(watchdog)),
		guestboot.IngressFile{Path: guestboot.IngressOriginPath, Mode: "0600", Content: guestboot.IngressOriginFile(x.ing.Origin)})

	var installed []string

	for _, f := range files {
		current, err := x.s.readFile(ctx, f.Path)
		if err == nil && current == f.Content {
			continue
		}

		err = x.s.installFile(ctx, f.Path, f.Mode, f.Content)
		if err != nil {
			return mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "%s cannot be installed on the bastion, so the records were left alone: %s", f.Path, quote(err.Error()))
		}

		installed = append(installed, f.Path)
	}

	if len(installed) == 0 {
		return nil
	}

	if slices.Contains(installed, guestboot.IngressUnitPath) {
		err = x.s.reload(ctx)
		if err != nil {
			return mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "systemd did not load and enable %s, so the records were left alone: %s", ingressService, quote(err.Error()))
		}
	}

	return x.j.Log("stdout", "installed "+strings.Join(installed, ", ")+" on the bastion, which builds its forwarding from them")
}

// reaches confirms that the CF API answers /v3/info through the bastion's
// tailnet address, which is where the records will send the bloc's names.
// The connection runs through the bastion's own forwarding, so it proves
// the table works and not only that it is listed.
func (x *ingressRun) reaches(ctx context.Context) error {
	status, body, err := fetch(ctx, pinnedClient(x.s.dial, x.ip), "https://"+x.apiHost()+"/v3/info", cfOutputMax)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "the CF API did not answer /v3/info through the bastion's tailnet address, so the records were left alone: %s", quote(err.Error()))
	}

	var info map[string]any

	if status != 200 || json.Unmarshal([]byte(body), &info) != nil {
		return mgmtenv.Refuse(blocenv.CodeIngressReconcileFailed, "the CF API answered /v3/info through the bastion's tailnet address with status %d and no JSON info, so the records were left alone", status)
	}

	return nil
}

// forwards reports whether the bastion's ocfp_ingress table sends the
// tailnet's web ports to HAProxy. A table that cannot be listed counts as
// missing.
func (x *ingressRun) forwards(ctx context.Context) (bool, error) {
	table, err := x.s.table(ctx)
	if err != nil {
		return false, x.j.Log("stdout", "the bastion's ocfp_ingress table cannot be listed: "+quote(err.Error()))
	}

	return bootstrap.IngressTableForwards(table, x.haproxy), nil
}

// verify waits until each record resolves to the bastion at the zone's
// authoritative nameservers, checks that the CF API answers at the HAProxy
// static the bastion forwards to, and writes the gate marker.
//
// It asks those nameservers directly rather than this host's resolver,
// which may have asked for a record before the reconcile step wrote it.
// The zone's SOA lets a resolver hold that negative answer for longer
// than the verify step waits, so the step would fail a correct record.
func (x *ingressRun) verify(ctx context.Context) (string, int, error) {
	for _, name := range []string{x.ing.Base, x.apiHost()} {
		err := x.resolves(ctx, name)
		if err != nil {
			return "", 0, err
		}
	}

	status, body, err := fetch(ctx, pinnedClient(x.s.dial, x.haproxy), "https://"+x.apiHost()+"/v3/info", cfOutputMax)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressVerifyFailed, "the CF API did not answer /v3/info behind the bastion's forwarding: %s", quote(err.Error()))
	}

	var info map[string]any

	if status != 200 || json.Unmarshal([]byte(body), &info) != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeIngressVerifyFailed, "the CF API answered /v3/info with status %d and no JSON info behind the bastion's forwarding", status)
	}

	err = os.WriteFile(x.gatePassed(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the ingress gate marker of %s: %w", x.bloc, err))
	}

	return fmt.Sprintf("%s and %s resolve to the bastion, and the CF API answers /v3/info at the HAProxy static the bastion forwards to", x.ing.Base, x.apiHost()), 0, nil
}

// resolves waits until name resolves to the bastion's tailnet address at
// the zone's authoritative nameservers, finding them first when no try
// has yet.
func (x *ingressRun) resolves(ctx context.Context, name string) error {
	for try := 1; ; try++ {
		if len(x.servers) == 0 {
			err := x.findServers(ctx)
			if err != nil {
				return err
			}
		}

		if len(x.servers) > 0 && x.agree(ctx, name) {
			return nil
		}

		if try >= x.s.resolveTries {
			if len(x.servers) == 0 {
				return mgmtenv.Refuse(blocenv.CodeIngressVerifyFailed, "neither Cloudflare nor an NS lookup reports the nameservers of the zone %s after %d tries, so %s cannot be checked at them", x.ing.Zone, try, name)
			}

			return mgmtenv.Refuse(blocenv.CodeIngressVerifyFailed, "%s does not resolve to the bastion's tailnet address after %d tries", name, try)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s to resolve: %w", name, ctx.Err())
		case <-time.After(x.s.resolvePause):
		}
	}
}

// findServers finds the zone's authoritative nameservers: those Cloudflare
// assigns it, which answer for a record as soon as Cloudflare writes it,
// and those an NS lookup of the zone finds, which public resolvers ask.
// Each appears once, in lower case with no trailing dot. A source that
// fails adds none, and the job's output says so. Once it finds some, it
// says in the job's output which it will ask.
func (x *ingressRun) findServers(ctx context.Context) error {
	var found []string

	add := func(list []string) {
		for _, s := range list {
			s = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
			if s != "" && !slices.Contains(found, s) {
				found = append(found, s)
			}
		}
	}

	var misses []string

	cf, err := x.s.zoneServers(ctx, x.token, x.ing.Zone)
	if err != nil {
		misses = append(misses, "Cloudflare does not report the nameservers of the zone "+x.ing.Zone)
	} else {
		add(cf)
	}

	ns, err := x.s.nameservers(ctx, x.ing.Zone)
	if err != nil {
		misses = append(misses, "an NS lookup of the zone "+x.ing.Zone+" failed: "+quote(err.Error()))
	} else {
		add(ns)
	}

	for _, miss := range misses {
		err = x.j.Log("stdout", miss)
		if err != nil {
			return err
		}
	}

	if len(found) == 0 {
		return nil
	}

	x.servers = found

	return x.j.Log("stdout", fmt.Sprintf("asking the authoritative nameservers of the zone %s directly, rather than this host's resolver: %s", x.ing.Zone, strings.Join(found, ", ")))
}

// agree is whether the zone's nameservers agree that name resolves to the
// bastion's tailnet address. Every nameserver that answers must hold that
// address for name, since a public resolver may ask any of them, and at
// least one must answer. A nameserver this host cannot reach says nothing
// about the record, so it neither agrees nor disagrees.
func (x *ingressRun) agree(ctx context.Context, name string) bool {
	answered := false

	for _, server := range x.servers {
		addrs, err := x.s.lookup(ctx, server, name)

		var dnsErr *net.DNSError

		switch {
		case err == nil && slices.Contains(addrs, x.ip):
			answered = true
		case err == nil, errors.As(err, &dnsErr) && dnsErr.IsNotFound:
			return false
		}
	}

	return answered
}

// askNameserver is a lookup that asks a nameserver, and no other, for a
// name's addresses, at port on the server. It dials the server with dial,
// and roots the name so no search domain of this host's is tried.
func askNameserver(port string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, server, host string) ([]string, error) {
	return func(ctx context.Context, server, host string) ([]string, error) {
		r := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dial(ctx, network, net.JoinHostPort(server, port))
			},
		}

		ctx, cancel := context.WithTimeout(ctx, ingressAskTimeout)
		defer cancel()

		if !strings.HasSuffix(host, ".") {
			host += "."
		}

		addrs, err := r.LookupHost(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("ask %s for %s: %w", server, host, err)
		}

		return addrs, nil
	}
}

// lookupNameservers is the zone's nameservers by an NS lookup through this
// host's resolver. The zone's NS records long predate any record the
// reconcile step writes, so no negative answer for them can be cached.
func lookupNameservers(ctx context.Context, zone string) ([]string, error) {
	records, err := net.DefaultResolver.LookupNS(ctx, zone)
	if err != nil {
		return nil, fmt.Errorf("look up the nameservers of %s: %w", zone, err)
	}

	hosts := make([]string, 0, len(records))
	for _, r := range records {
		hosts = append(hosts, r.Host)
	}

	return hosts, nil
}

// codedStep makes every failure of fn leave as a refusal with code, unless
// it already is one, so the step's outcome and code say what stopped it.
func codedStep(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return func(ctx context.Context) (string, int, error) {
		msg, exit, err := fn(ctx)

		var (
			refusal *mgmtenv.Refusal
			failure *mgmtStepError
		)

		switch {
		case errors.As(err, &refusal):
			return "", 0, err
		case errors.As(err, &failure):
			return "", 0, mgmtenv.Refuse(code, "%s", failure.Error())
		case err != nil:
			return "", 0, err
		case exit != 0:
			return "", 0, mgmtenv.Refuse(code, "the step exited %d; the job's log holds its output", exit)
		}

		return msg, 0, nil
	}
}

// hostIngressReconcile is the verb as it runs on the bastion.
func hostIngressReconcile() ingressReconcile {
	dialer := &net.Dialer{Timeout: cfDialTimeout}

	return ingressReconcile{
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		config:    func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		vault: func(bloc string) (blocenv.VaultReader, error) {
			c, err := vault.NewClientForBloc(bloc)
			if err != nil {
				return nil, fmt.Errorf("reach the vault of %s: %w", bloc, err)
			}

			return vault.NewSafe(c), nil
		},
		token: func(bloc string, cfg *config.Config) string {
			c, err := vault.NewClientForBloc(bloc)
			if err != nil {
				return bootstrap.IngressAPIToken(cfg, nil)
			}

			return bootstrap.IngressAPIToken(cfg, vault.NewSafe(c))
		},
		tailnet: hostTailnetStatus,
		dns:     func(token string) bootstrap.IngressDNS { return cloudflare.NewClient(token, nil) },
		table: func(ctx context.Context) (string, error) {
			return hostOutput(ctx, "sudo", "-n", "nft", "list", "table", "ip", "ocfp_ingress")
		},
		rebuild: func(ctx context.Context) error {
			_, err := hostOutput(ctx, "sudo", "-n", "systemctl", "restart", ingressService)

			return err
		},
		readFile: func(ctx context.Context, p string) (string, error) {
			return hostOutput(ctx, "sudo", "-n", "cat", p)
		},
		installFile: hostInstallFile,
		reload: func(ctx context.Context) error {
			_, err := hostOutput(ctx, "sudo", "-n", "systemctl", "daemon-reload")
			if err == nil {
				_, err = hostOutput(ctx, "sudo", "-n", "systemctl", "enable", ingressService)
			}

			return err
		},
		zoneServers: func(ctx context.Context, token, zone string) ([]string, error) {
			return cloudflare.NewClient(token, nil).ZoneNameServers(ctx, zone)
		},
		nameservers:  lookupNameservers,
		lookup:       askNameserver("53", dialer.DialContext),
		dial:         dialer.DialContext,
		resolveTries: ingressResolveTries,
		resolvePause: ingressResolvePause,
	}
}

// hostInstallFile writes content to a file beside p through sudo, sets
// its mode, and renames it over p, so a reader never sees half a file.
func hostInstallFile(ctx context.Context, p, mode, content string) error {
	next := p + ".ocfp-new"

	_, err := hostOutput(ctx, "sudo", "-n", "mkdir", "-p", filepath.Dir(p))
	if err != nil {
		return err
	}

	tee := exec.CommandContext(ctx, "sudo", "-n", "tee", next) //nolint:gosec // a fixed command on a path from the guestboot constants
	tee.Stdin = strings.NewReader(content)
	tee.Stdout = io.Discard

	err = tee.Run()
	if err != nil {
		return fmt.Errorf("sudo -n tee %s: %w", next, err)
	}

	_, err = hostOutput(ctx, "sudo", "-n", "chmod", mode, next)
	if err == nil {
		_, err = hostOutput(ctx, "sudo", "-n", "mv", "-f", next, p)
	}

	return err
}

// hostTailnetStatus is `tailscale status --json`, run through sudo when
// the host's tailscale refuses the worker's user.
func hostTailnetStatus(ctx context.Context) ([]byte, error) {
	out, err := hostOutput(ctx, "tailscale", "status", "--json")
	if err == nil {
		return []byte(out), nil
	}

	out, err = hostOutput(ctx, "sudo", "-n", "tailscale", "status", "--json")
	if err != nil {
		return nil, err
	}

	return []byte(out), nil
}

// hostOutput runs name with args and returns what it printed. A failure
// names the command and its exit, and keeps its output out.
func hostOutput(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // fixed commands with fixed arguments
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}

	return string(out), nil
}
