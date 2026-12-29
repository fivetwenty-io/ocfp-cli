//go:build unix

package jobexec

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	tdDirectorAddr = tdDirectorIP + ":25555"

	// The working state that delete-env leaves once it has deleted the VM.
	tdStateNoVM = `{"current_vm_cid":"","current_disk_id":"disk-1","disks":[{"cid":"disk-1"}],"stemcells":[{"id":"sc-1"}],"current_stemcell_id":"sc-1"}`

	directorTLS  = `{"Lines":["Fetching info: Performing request GET 'https://192.0.2.9:25555/info': tls: failed to verify certificate: x509: certificate signed by unknown authority"]}`
	directorBusy = `{"Lines":["Finding orphaned disks:\n Director responded with non-successful status code '502' response 'Bad Gateway'"]}`
	directorSlow = `{"Lines":["Finding orphaned disks: Performing request GET '/disks': net/http: timeout awaiting response headers"]}`
	uaaDown      = `{"Lines":["Requesting token via client credentials grant: Post 'https://192.0.2.9:8443/oauth/token': dial tcp 192.0.2.9:8443: connect: connection refused"]}`
)

// dialError is what a dialer returns for a connection that err ended.
func dialError(err error) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: err}
}

func connectError(no syscall.Errno) error {
	return dialError(os.NewSyscallError("connect", no))
}

// begunDeleteEnv leaves a bloc whose bosh delete-env has begun and failed,
// and whose mgmt director no longer lists its orphaned disks, answering
// with answer. dialed is what a dial of the director then gives.
func begunDeleteEnv(t *testing.T, answer string, dialed error) *tdMgmtFake {
	t.Helper()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "delenv-fails", "")

	if code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh); code == 0 || refusedWith(got) != codeTeardownDeleteEnvFailed {
		t.Fatalf("the first mgmt-bosh = %d, %q, want %s", code, got.steps(), codeTeardownDeleteEnvFailed)
	}

	must(t, os.Remove(filepath.Join(f.out, "delenv-fails")))
	f.write(t, "orphans-refused-mgmt", answer)

	f.t.dial = func(_ context.Context, addr string) error {
		if addr != tdDirectorAddr {
			t.Errorf("the verb dialed %s, want %s", addr, tdDirectorAddr)
		}

		return dialed
	}

	return f
}

func (f *tdMgmtFake) workState() string {
	return filepath.Join(f.tdDir(), tdDeleteEnvDir, tdMgmt+"-state.json")
}

// deleteEnvs is how often bosh got delete-env.
func (f *tdMgmtFake) deleteEnvs(t *testing.T) int {
	t.Helper()

	var n int

	for _, c := range f.boshCalls(t) {
		if strings.HasPrefix(c, "delete-env ") {
			n++
		}
	}

	return n
}

// After a delete-env has begun, a mgmt director that nothing can connect to
// is gone, and the verb goes on from that run's working state.
func TestTeardownMgmtBoshGoesOnOnceTheDirectorIsGone(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		dialed error
		state  string
		want   string
	}{
		"refused":                              {connectError(syscall.ECONNREFUSED), tdCreateEnvState, "refuses the connection"},
		"no host there":                        {connectError(syscall.EHOSTUNREACH), tdCreateEnvState, "no host"},
		"a timeout with the VM deleted":        {dialError(os.ErrDeadlineExceeded), tdStateNoVM, "names no VM"},
		"the kernel's timeout, the VM deleted": {connectError(syscall.ETIMEDOUT), tdStateNoVM, "names no VM"},
		"a timeout with the state removed":     {dialError(os.ErrDeadlineExceeded), "", "names no VM"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := begunDeleteEnv(t, askedDown, c.dialed)

			if c.state == "" {
				must(t, os.Remove(f.workState()))
			} else {
				must(t, os.WriteFile(f.workState(), []byte(c.state), 0o600))
			}

			code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
			if code != 0 {
				t.Fatalf("mgmt-bosh = %d, %q, %q", code, got.steps(), got.logs)
			}

			logs := strings.Join(got.logs, "\n")
			for _, want := range []string{tdDirectorAddr, c.want, "goes on from that run's working state"} {
				if !strings.Contains(logs, want) {
					t.Errorf("the log %q lacks %q", logs, want)
				}
			}

			if msg := got.finished(blocStepPreflight).Message; !strings.Contains(msg, "is gone") || strings.Contains(msg, "lists no deployment") {
				t.Errorf("the preflight says %q", msg)
			}

			if _, err := os.Stat(filepath.Join(f.tdDir(), tdMgmtDeletedName)); err != nil {
				t.Errorf("the mgmt director is not recorded as deleted: %v", err)
			}
		})
	}
}

// Anything else doesn't show the director gone, so the verb refuses, runs no
// second delete-env, and leaves every file as it was.
func TestTeardownMgmtBoshRefusesUnlessTheDirectorIsGone(t *testing.T) {
	t.Parallel()

	timeout := dialError(os.ErrDeadlineExceeded)

	for name, c := range map[string]struct {
		answer string
		dialed error
		state  string
		want   []string
	}{
		"a timeout with the VM still named": {askedDown, timeout, tdCreateEnvState, []string{"vm-1", "may still be there", "IaaS"}},
		"a state that does not parse":       {askedDown, timeout, `{"current_vm_cid":`, []string{"working state", "whether the director's VM is deleted"}},
		"a TLS error":                       {directorTLS, nil, tdStateNoVM, []string{"something answers at"}},
		"an HTTP answer":                    {directorBusy, nil, tdStateNoVM, []string{"something answers at"}},
		"an answer that takes too long":     {directorSlow, nil, tdStateNoVM, []string{"something answers at"}},
		"a UAA that is down":                {uaaDown, nil, tdStateNoVM, []string{"something answers at"}},
		"no network":                        {askedDown, connectError(syscall.ENETUNREACH), tdStateNoVM, []string{"this host's network"}},
		"a name that does not resolve":      {askedDown, dialError(&net.DNSError{Err: "no such host", Name: "director", IsNotFound: true}), tdStateNoVM, []string{"this host's network"}},
		"a name server that is slow":        {askedDown, dialError(&net.DNSError{Err: "i/o timeout", Name: "director", IsTimeout: true}), tdStateNoVM, []string{"this host's network"}},
		"no local port left":                {askedDown, connectError(syscall.EAGAIN), tdStateNoVM, []string{"this host's network"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := begunDeleteEnv(t, c.answer, c.dialed)
			must(t, os.WriteFile(f.workState(), []byte(c.state), 0o600))

			f.refusesAsNotGone(t, c.want)
		})
	}
}

// refusesAsNotGone runs mgmt-bosh and fails the test unless its preflight
// refuses with a message that holds want, and changes nothing.
func (f *tdMgmtFake) refusesAsNotGone(t *testing.T, want []string) {
	t.Helper()

	before, ran := f.holdings(t), f.deleteEnvs(t)

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownPreflightFailed {
		t.Fatalf("mgmt-bosh = %d, %q, want %s", code, got.steps(), codeTeardownPreflightFailed)
	}

	msg := got.finished(blocStepPreflight).Message
	for _, w := range append(want, "then retry") {
		if !strings.Contains(msg, w) {
			t.Errorf("the refusal %q lacks %q", msg, w)
		}
	}

	if n := f.deleteEnvs(t); n != ran {
		t.Errorf("bosh got %d more delete-env calls", n-ran)
	}

	f.unchanged(t, before)
}

// A working state that cannot be read says nothing about the VM.
func TestTeardownMgmtBoshRefusesATimeoutWithAnUnreadableState(t *testing.T) {
	t.Parallel()

	f := begunDeleteEnv(t, askedDown, dialError(os.ErrDeadlineExceeded))
	must(t, os.Remove(f.workState()))
	must(t, os.Mkdir(f.workState(), 0o700))

	f.refusesAsNotGone(t, []string{"working state", "whether the director's VM is deleted"})
}

// Without a begun delete-env, a director that is down is only down, and the
// verb doesn't dial it.
func TestTeardownMgmtBoshRefusesADownDirectorBeforeADeleteEnv(t *testing.T) {
	t.Parallel()

	f := tdMgmtFakeWith(t, verbTeardownRescue)
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "orphans-refused-mgmt", askedDown)

	f.t.dial = func(context.Context, string) error {
		t.Error("the verb dialed the director")

		return connectError(syscall.ECONNREFUSED)
	}

	code, got := runTD(t, f.tdFake, teardownDeploy.mgmtBosh)
	if code == 0 || refusedWith(got) != codeTeardownDirectorDown {
		t.Fatalf("mgmt-bosh = %d, %q, want %s", code, got.steps(), codeTeardownDirectorDown)
	}
}

// A cancel during the dial stops the job, whatever the dial gives.
func TestTeardownMgmtBoshStopsOnACancelDuringTheDial(t *testing.T) {
	t.Parallel()

	for name, ends := range map[string]error{
		"the dial is stopped": dialError(context.Canceled),
		"the dial is refused": connectError(syscall.ECONNREFUSED),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := begunDeleteEnv(t, askedDown, nil)
			before, ran := f.holdings(t), f.deleteEnvs(t)
			j, _ := newTestJob(t)

			f.t.dial = func(ctx context.Context, _ string) error {
				j.cancel()
				<-ctx.Done()

				return ends
			}

			_, err := f.t.mgmtBosh(t.Context(), j)
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("a canceled mgmt-bosh = %v, want ErrCanceled", err)
			}

			if n := f.deleteEnvs(t); n != ran {
				t.Errorf("bosh got %d more delete-env calls", n-ran)
			}

			f.unchanged(t, before)
		})
	}
}

// The host's own dial keeps the type of its error.
func TestDialDirector(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)

	addr := l.Addr().String()

	if err := dialDirector(t.Context(), addr); err != nil {
		t.Errorf("a dial of an open port = %v", err)
	}

	must(t, l.Close())

	// A parallel test can take a port that was closed again. Port 1 is never
	// handed out as a free port, and nothing listens on it.
	if err := dialDirector(t.Context(), "127.0.0.1:1"); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("a dial of a closed port = %v, want a refused connection", err)
	}

	ctx, stop := context.WithTimeout(t.Context(), 0)
	defer stop()

	if err := dialDirector(ctx, addr); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a dial that has no time left = %v, want a timeout", err)
	}
}
