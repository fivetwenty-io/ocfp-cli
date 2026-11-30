package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// dnsChallengeTokenKey is the key that holds the token in its leaf.
const dnsChallengeTokenKey = vault.DNSChallengeTokenKey

// dnsChallengeTokenPrefix starts the name of the token in Cloudflare, so an
// operator can tell it from every other token in the dashboard.
const dnsChallengeTokenPrefix = "ocfp-dns-challenge-" // #nosec G101 -- a token name prefix, not a credential

// codeDNSChallengeTokenNeeded refuses a bloc whose acme section is on when
// no DNS challenge token could be minted and none could be asked for, or
// none was entered.
const codeDNSChallengeTokenNeeded = "DNS_CHALLENGE_TOKEN_NEEDED" // #nosec G101 -- a refusal code, not a credential

// dnsChallengeDeps is what the DNS challenge step reaches outside itself.
// A test passes a fake doer and a fake terminal, so no test touches the
// network or reads a real terminal.
type dnsChallengeDeps struct {
	// doer carries the trace call and every Cloudflare API call. A nil
	// doer means a default client with a timeout.
	doer interface {
		Do(req *http.Request) (*http.Response, error)
	}
	// stdinTerminal reports whether standard input is a terminal. Nil
	// means the live check.
	stdinTerminal func() bool
	// readHidden reads one line typed at that terminal, with its echo
	// off. Nil means the live read.
	readHidden func() ([]byte, error)
}

// terminal reports whether the step may ask for a token.
func (d dnsChallengeDeps) terminal() bool {
	if d.stdinTerminal != nil {
		return d.stdinTerminal()
	}

	return term.IsTerminal(int(os.Stdin.Fd())) // #nosec G115 -- a file descriptor fits in int
}

// hidden reads one line with the terminal's echo off.
func (d dnsChallengeDeps) hidden() ([]byte, error) {
	if d.readHidden != nil {
		return d.readHidden()
	}

	return term.ReadPassword(int(os.Stdin.Fd())) // #nosec G115 -- a file descriptor fits in int
}

// dnsChallengePath returns the leaf that holds the DNS challenge token. It
// sits beside the first-run code in the bloc's operator tree, which only
// the admin policy reads.
func dnsChallengePath(bloc string) string {
	return vault.DNSChallengeTokenPath(bloc)
}

// runPopulateDNSChallenge is the DNS challenge part of 'ocfp vault
// populate'. It makes the token that lets the managing system obtain its
// certificate through a DNS challenge, pins it to the bloc's egress range,
// and stores it at the operator leaf. It prints the range that it used and
// never the token.
//
// A bloc with no Cloudflare zone needs nothing here. A bloc whose own
// Cloudflare token can't be read gets no token, and the step says so and
// returns, unless its acme section is on. A leaf that
// already holds a token is left alone, so a rerun never makes a second
// token. A dry run makes no call and no write.
//
// When the bloc's acme section is on, the step also records the zone in
// the acme leaf. The zone id comes only from the Cloudflare API, resolved
// from cloudflare.zone, and the step first proves that the challenge
// token can list that zone's DNS records. Before it mints, the step checks
// that the bloc's token may create tokens, and a refusal names the
// permission it lacks. When the token can't be minted, because the bloc's
// token can't be read, lacks that permission, or Cloudflare refuses, the
// step
// asks at a terminal for a token made in the dashboard, checks it, and
// stores it. With no terminal, it prints what to do and refuses with a
// code.
func runPopulateDNSChallenge(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc string,
	dryRun bool,
	deps dnsChallengeDeps,
) error {
	if cfg == nil || cfg.Cloudflare == nil || strings.TrimSpace(cfg.Cloudflare.Zone) == "" {
		logger.Get().Debugw("No Cloudflare zone is configured, so no DNS challenge token is made", "bloc", bloc)

		return nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	leaf := dnsChallengePath(bloc)

	acme := config.ACMEEnabled(cfg.ACME)

	storedToken, err := dnsChallengeStoredToken(store, leaf)
	if err != nil {
		return err
	}

	if storedToken != "" {
		return keepStoredDNSChallenge(ctx, w, store, cfg, bloc, storedToken, dryRun, deps)
	}

	if dryRun {
		return printDNSDryRun(w, cfg, bloc, leaf)
	}

	blocToken := vault.ResolveSecretRef(store, cfg.Cloudflare.APIToken, cfg.Cloudflare.APITokenVaultPath)
	if blocToken == "" {
		reason := "The bloc's Cloudflare token couldn't be read"
		if acme {
			return pasteDNSChallengeToken(ctx, w, store, cfg, bloc, "", reason, deps)
		}

		return printDNS(w, "%s, so no DNS challenge token was made for %s. "+
			"A bloc whose acme section is on asks for one at a terminal instead.\n", reason, leaf)
	}

	err = cloudflare.NewClient(blocToken, deps.doer).CheckCanMintTokens(ctx)
	if err != nil && acme && cloudflare.CodeOf(err) == cloudflare.CodeTokenCannotMint {
		return pasteDNSChallengeToken(ctx, w, store, cfg, bloc, blocToken,
			"The bloc's Cloudflare token can't mint the DNS challenge token ("+err.Error()+")", deps)
	}

	if err != nil {
		return fmt.Errorf("checking the bloc's Cloudflare token before making the DNS challenge token: %w", err)
	}

	return mintDNSChallenge(ctx, w, store, cfg, bloc, blocToken, leaf, deps)
}

// keepStoredDNSChallenge leaves a stored token as it is. When the bloc's
// acme section is on, it checks the stored token against the zone and
// records the zone.
func keepStoredDNSChallenge(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc, storedToken string,
	dryRun bool,
	deps dnsChallengeDeps,
) error {
	err := printDNS(w, "The DNS challenge token is already stored at %s, so it was left as it is.\n",
		dnsChallengePath(bloc))
	if err != nil || !config.ACMEEnabled(cfg.ACME) {
		return err
	}

	if dryRun {
		return printDNS(w, "DRY RUN: Would check the stored token against zone %s and record the zone at %s\n",
			cfg.Cloudflare.Zone, vault.ACMEConfigPath(bloc))
	}

	resolver := vault.ResolveSecretRef(store, cfg.Cloudflare.APIToken, cfg.Cloudflare.APITokenVaultPath)

	return recordACMEZone(ctx, w, store, cfg, bloc, resolver, storedToken, "", deps)
}

// printDNSDryRun says what a run with no stored token would do.
func printDNSDryRun(w io.Writer, cfg *config.Config, bloc, leaf string) error {
	err := printDNS(w, "DRY RUN: Would make a DNS challenge token for zone %s, pinned to %s, and store it at %s\n",
		cfg.Cloudflare.Zone, dnsEgressPlan(cfg), leaf)
	if err != nil || !config.ACMEEnabled(cfg.ACME) {
		return err
	}

	return printDNS(w, "DRY RUN: Would check the token against zone %s and record the zone at %s\n",
		cfg.Cloudflare.Zone, vault.ACMEConfigPath(bloc))
}

// mintDNSChallenge pins the token to the bloc's egress range, makes it,
// and stores it.
func mintDNSChallenge(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc, blocToken, leaf string,
	deps dnsChallengeDeps,
) error {
	prefixes, err := config.ParseEgressRanges(cfg.EgressRanges)
	if err != nil {
		return fmt.Errorf("reading the bloc's egress range: %w", err)
	}

	egress, err := cloudflare.ResolveEgress(ctx, deps.doer, prefixes)
	if err != nil {
		return fmt.Errorf("pinning the DNS challenge token: %w", err)
	}

	err = printDNS(w, "The DNS challenge token will accept requests only from %s, which came from %s.\n",
		strings.Join(egress.Ranges, ", "), egressSourceText(egress.Source))
	if err != nil {
		return err
	}

	return createAndStoreDNSChallenge(ctx, w, store, cfg, bloc, blocToken, leaf, egress, deps)
}

// createAndStoreDNSChallenge makes the token in Cloudflare and stores it.
func createAndStoreDNSChallenge(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc, blocToken, leaf string,
	egress cloudflare.Egress,
	deps dnsChallengeDeps,
) error {
	client := cloudflare.NewClient(blocToken, deps.doer)

	_, zoneID, err := client.ResolveAccountAndZone(ctx, cfg.Cloudflare.Zone)
	if err != nil {
		return fmt.Errorf("finding the zone for the DNS challenge token: %w", err)
	}

	name := dnsChallengeTokenPrefix + bloc

	value, err := client.CreateDNSChallengeToken(ctx, name, zoneID, egress.Ranges)
	if err != nil && cloudflare.CodeOf(err) == cloudflare.CodeTokenRefused && config.ACMEEnabled(cfg.ACME) {
		return pasteDNSChallengeToken(ctx, w, store, cfg, bloc, blocToken,
			"Cloudflare wouldn't make the DNS challenge token ("+err.Error()+")", deps)
	}

	if err != nil {
		return fmt.Errorf("making the DNS challenge token: %w", err)
	}

	err = store.SetMultiple(leaf, map[string]interface{}{dnsChallengeTokenKey: value})
	if err != nil {
		return fmt.Errorf("the DNS challenge token %q was made in Cloudflare but could not be stored at %s, "+
			"so delete that token in the Cloudflare dashboard and run populate again: %w", name, leaf, err)
	}

	err = printDNS(w, "Stored the DNS challenge token at %s.\n", leaf)
	if err != nil || !config.ACMEEnabled(cfg.ACME) {
		return err
	}

	return recordACMEZone(ctx, w, store, cfg, bloc, blocToken, value, zoneID, deps)
}

// pasteDNSChallengeToken is the fallback when the token can't be minted.
// On a terminal, it warns that the pasted token's scope can't be fully
// verified, reads the token with the echo off, resolves the zone id with
// the bloc's token or else the pasted token's own zone list, checks the
// token against the zone, proves it can edit the zone by writing and
// removing one TXT record, and only then stores it and records the zone.
// With no terminal, it prints what to do and refuses with a code. It never
// prints the token.
func pasteDNSChallengeToken(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc, blocToken, reason string,
	deps dnsChallengeDeps,
) error {
	zone := strings.TrimSpace(cfg.Cloudflare.Zone)
	leaf := dnsChallengePath(bloc)

	if !deps.terminal() {
		err := printDNS(w, "%s, so no DNS challenge token was made. Make one in the Cloudflare dashboard "+
			"with only the Zone DNS Edit permission, on zone %s alone. Then run 'ocfp vault populate' "+
			"again on a terminal and paste it at the hidden prompt. Populate checks it and stores it at %s.\n",
			reason, zone, leaf)
		if err != nil {
			return err
		}

		return &cloudflare.TokenError{
			Code:   codeDNSChallengeTokenNeeded,
			Detail: "the bloc's acme section needs a DNS challenge token, and standard input isn't a terminal to ask for one",
		}
	}

	err := printDNS(w, "%s. Paste a DNS challenge token made in the Cloudflare dashboard with only the "+
		"Zone DNS Edit permission, on zone %s alone. ocfp checks that it can edit this zone by writing "+
		"one TXT record named %s and removing it, but it can't check that the token can do nothing more, "+
		"so give it no other permission.\n"+
		"DNS challenge token for zone %s (input hidden): ", reason, zone, cloudflare.ProbeName(zone), zone)
	if err != nil {
		return err
	}

	raw, err := deps.hidden()
	token := strings.TrimSpace(string(raw))
	clear(raw)

	_ = printDNS(w, "\n")

	if err != nil {
		return fmt.Errorf("reading the DNS challenge token: %w", err)
	}

	if token == "" {
		return &cloudflare.TokenError{Code: codeDNSChallengeTokenNeeded, Detail: "no DNS challenge token was entered"}
	}

	zoneID, err := checkDNSChallengeZone(ctx, cfg, blocToken, token, "", deps)
	if err != nil {
		return err
	}

	err = cloudflare.NewClient(token, deps.doer).ProbeZoneEdit(ctx, zoneID, zone)
	if err != nil {
		return fmt.Errorf("checking that the DNS challenge token can edit zone %s: %w", zone, scrubToken(err, token))
	}

	err = store.SetMultiple(leaf, map[string]interface{}{dnsChallengeTokenKey: token})
	if err != nil {
		return fmt.Errorf("storing the DNS challenge token at %s: %w", leaf, err)
	}

	err = printDNS(w, "Stored the DNS challenge token at %s.\n", leaf)
	if err != nil {
		return err
	}

	return writeACMEZone(w, store, cfg, bloc, zoneID)
}

// recordACMEZone checks the challenge token against the zone and records
// the zone in the bloc's acme leaf.
func recordACMEZone(
	ctx context.Context,
	w io.Writer,
	store vault.SafeInterface,
	cfg *config.Config,
	bloc, resolverToken, challengeToken, zoneID string,
	deps dnsChallengeDeps,
) error {
	zoneID, err := checkDNSChallengeZone(ctx, cfg, resolverToken, challengeToken, zoneID, deps)
	if err != nil {
		return err
	}

	return writeACMEZone(w, store, cfg, bloc, zoneID)
}

// checkDNSChallengeZone returns the zone's id and proves that the
// challenge token works on it. When zoneID is empty, it resolves the id
// from cloudflare.zone through the Cloudflare API, with the resolver
// token when there is one and otherwise with the challenge token's own
// zone list. It then lists the zone's DNS records with the challenge
// token. A zone id that Cloudflare doesn't know is refused with its own
// code, which blames the zone and not the token.
func checkDNSChallengeZone(
	ctx context.Context,
	cfg *config.Config,
	resolverToken, challengeToken, zoneID string,
	deps dnsChallengeDeps,
) (string, error) {
	zone := strings.TrimSpace(cfg.Cloudflare.Zone)

	if zoneID == "" {
		if resolverToken == "" {
			resolverToken = challengeToken
		}

		var err error

		_, zoneID, err = cloudflare.NewClient(resolverToken, deps.doer).ResolveAccountAndZone(ctx, zone)
		if err != nil {
			return "", fmt.Errorf("finding the id of zone %s for the DNS challenge: %w", zone, scrubToken(err, challengeToken))
		}
	}

	err := cloudflare.NewClient(challengeToken, deps.doer).CheckZoneRecords(ctx, zoneID)
	if err != nil {
		return "", fmt.Errorf("checking the DNS challenge token against zone %s: %w", zone, err)
	}

	return zoneID, nil
}

// scrubToken returns err with token removed from its text, in case a
// Cloudflare answer ever echoed it. It keeps err itself when the text
// doesn't hold the token, so a caller can still match the error.
func scrubToken(err error, token string) error {
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}

	return errors.New(strings.ReplaceAll(err.Error(), token, "[token]"))
}

// writeACMEZone records the zone and its id in the bloc's acme leaf, when
// the bloc's acme section is on.
func writeACMEZone(w io.Writer, store vault.SafeInterface, cfg *config.Config, bloc, zoneID string) error {
	if !config.ACMEEnabled(cfg.ACME) {
		return nil
	}

	zone := strings.TrimSpace(cfg.Cloudflare.Zone)
	accepted, _ := config.ACMETermsAccepted(cfg.ACME)

	changed, err := vault.WriteACMERecord(store, bloc, vault.ACMERecord{
		Zone:        zone,
		ZoneID:      zoneID,
		Directory:   cfg.ACME.Directory,
		AcceptTerms: accepted,
	})
	if err != nil {
		return fmt.Errorf("recording the zone for the DNS challenge: %w", err)
	}

	if !changed {
		return printDNS(w, "The acme record at %s already names zone %s (id %s).\n", vault.ACMEConfigPath(bloc), zone, zoneID)
	}

	return printDNS(w, "Recorded zone %s (id %s, from the Cloudflare API) at %s.\n", zone, zoneID, vault.ACMEConfigPath(bloc))
}

// dnsChallengeStoredToken returns the token the leaf already holds, or the
// empty string. A leaf that doesn't exist yet holds none. The caller never
// prints the value.
func dnsChallengeStoredToken(store vault.SafeInterface, leaf string) (string, error) {
	if store == nil {
		return "", vault.ErrFirstRunNoVault
	}

	data, err := store.GetAll(leaf)
	if errors.Is(err, vault.ErrSecretNotFound) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("reading the DNS challenge leaf %s: %w", leaf, err)
	}

	value, _ := data[dnsChallengeTokenKey].(string)

	return strings.TrimSpace(value), nil
}

// dnsEgressPlan says, for a dry run, where the filter would come from.
func dnsEgressPlan(cfg *config.Config) string {
	if len(cfg.EgressRanges) > 0 {
		return "the egress_ranges setting (" + strings.Join(cfg.EgressRanges, ", ") + ")"
	}

	return "this host's egress address, read from Cloudflare's trace endpoint"
}

// egressSourceText turns an egress source into words.
func egressSourceText(source string) string {
	if source == cloudflare.EgressFromSetting {
		return "the egress_ranges setting"
	}

	return "this host's address as Cloudflare's trace endpoint reported it"
}

// printDNS writes one line of the step's output.
func printDNS(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format, args...)
	if err != nil {
		return fmt.Errorf("printing the DNS challenge notice: %w", err)
	}

	return nil
}
