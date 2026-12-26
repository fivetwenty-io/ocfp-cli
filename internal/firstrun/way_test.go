package firstrun

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	root "github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// setupCommandWords is how a refusal names the way that fits a
// certificate the setup page won't take the code over.
const setupCommandWords = "the deployment's own setup command"

func refusedWait(t *testing.T, status string, roots func(testCA) Options) error {
	t.Helper()

	ca := newTestCA(t)
	setup := startFakeSetup(t, ca, http.StatusOK)
	setup.playStatuses(status)

	opts := roots(ca)
	opts.Timeout, opts.Interval = 3*time.Second, time.Millisecond

	err := Wait(context.Background(), Target{Origin: setup.origin}, opts)
	if len(setup.seen()) != 0 {
		t.Errorf("asked for a challenge: %v", setup.seen())
	}

	return err
}

func trusting(ca testCA) Options { return Options{Roots: ca.pool} }

func TestWaitNamesTheSetupCommandOverAPrivateCA(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"nothing pending":   `{"tls":"deployment-ca","tlsCode":"","tlsReason":""}`,
		"an untrusted CA":   `{"tls":"deployment-ca","tlsCode":"TLS_CERTIFICATE_PENDING","tlsReason":"TLS_CERTIFICATE_UNTRUSTED"}`,
		"a renewal failing": `{"tls":"deployment-ca","tlsCode":"TLS_RENEWAL_FAILING","tlsReason":""}`,
	} {
		err := refusedWait(t, status, trusting)
		if root.CodeOf(err) != CodeNotBrowserTrusted || !strings.Contains(err.Error(), setupCommandWords) {
			t.Errorf("%s: %v, want %s naming %q", name, err, CodeNotBrowserTrusted, setupCommandWords)
		}
	}
}

func TestWaitNamesTheSetupCommandForAnAddressItCannotVerify(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]string{
		"at the status":    `{"tls":"deployment-ca"}`,
		"at the challenge": statusPublic,
	} {
		err := refusedWait(t, status, func(ca testCA) Options {
			opts := Options{Roots: newTestCA(t).pool}
			if status == statusPublic {
				opts.StatusRoots = ca.pool
			}

			return opts
		})
		if root.CodeOf(err) != CodeLinkUntrusted || !strings.Contains(err.Error(), setupCommandWords) {
			t.Errorf("%s: %v, want %s naming %q", name, err, CodeLinkUntrusted, setupCommandWords)
		}
	}
}

// Over a private CA the status is all the wait reads, so it has to say
// that setup is done and not send the operator to set up again.
func TestWaitSaysAPrivateCADeploymentIsAlreadySetUp(t *testing.T) {
	t.Parallel()

	err := refusedWait(t, `{"initialized":true,"tls":"deployment-ca","tlsCode":"","tlsReason":""}`, trusting)
	if root.CodeOf(err) != CodeAlreadySetUp {
		t.Fatalf("Wait = %v, want %s", err, CodeAlreadySetUp)
	}
}
