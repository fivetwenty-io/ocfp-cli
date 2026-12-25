//go:build unix

package jobexec

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/foundation"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// foundationAPI is the Proxmox VE API of a test. It answers each path with a
// value or an error, and records what was read.
type foundationAPI struct {
	answers map[string]any
	read    []string
}

func (a *foundationAPI) GetCtx(_ context.Context, path string, _ map[string]any) (any, error) {
	a.read = append(a.read, path)

	if err, ok := a.answers[path].(error); ok {
		return nil, err
	}

	return a.answers[path], nil
}

// foundationRig is the verb against a prepared Proxmox VE.
func foundationRig() (*foundationAPI, foundationCheck) {
	held := map[string]any{}
	for _, p := range foundation.RolePrivileges() {
		held[p] = 1
	}

	api := &foundationAPI{answers: map[string]any{
		"/version":                  map[string]any{"version": "9.0.3"},
		"/access/permissions":       map[string]any{"/": held},
		"/cluster/firewall/options": map[string]any{"enable": 1},
	}, read: nil}

	return api, foundationCheck{
		bloc:   func() (string, error) { return "bloc-a", nil },
		config: func(string) (*config.Config, error) { return &config.Config{}, nil }, //nolint:exhaustruct // the fake dial reads nothing
		dial:   func(*config.Config) (leftover.Getter, error) { return api, nil },
	}
}

func runFoundation(t *testing.T, s foundationCheck) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := s.run(t.Context(), j)
	if err != nil {
		t.Fatalf("the check failed to report: %v", err)
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestAPreparedFoundationPassesTheCheck(t *testing.T) {
	t.Parallel()

	_, s := foundationRig()

	code, got := runFoundation(t, s)
	if code != 0 {
		t.Fatalf("exit code %d with %q, want 0", code, got.warnings())
	}

	want := []string{
		"step_started render", "step_finished render succeeded",
		"step_started token", "step_finished token succeeded",
		"step_started privileges", "step_finished privileges succeeded",
		"step_started firewall", "step_finished firewall succeeded",
	}
	if !slices.Equal(got.steps(), want) {
		t.Errorf("the steps are %q, want %q", got.steps(), want)
	}

	if msg := got.finished("token").Message; !strings.Contains(msg, "9.0.3") {
		t.Errorf("the token step says %q, without the version", msg)
	}
}

// TestAnUnpreparedFoundationNamesWhatIsLeft checks that each thing a person
// has to prepare fails its own step under its own code, and that no later
// step then runs.
func TestAnUnpreparedFoundationNamesWhatIsLeft(t *testing.T) {
	t.Parallel()

	partial := map[string]any{}
	for _, p := range foundation.RolePrivileges() {
		partial[p] = 1
	}

	maps.DeleteFunc(partial, func(p string, _ any) bool { return p == "VM.Backup" || p == "VM.Snapshot" })

	for _, c := range []struct {
		name, path string
		answer     any
		step, code string
		says       string
		reads      int
	}{
		{"a refused token", "/version", pveapierrors.NewEnvelopeError(http.StatusUnauthorized, "no such token", nil),
			"token", blocenv.CodePVETokenRefused, "token", 1},
		{"a cluster that does not answer", "/version", errors.New("dial tcp 192.0.2.7:8006: refused"),
			"token", blocenv.CodePVECheckFailed, "/version", 1},
		{"a role without two privileges", "/access/permissions", map[string]any{"/": partial},
			"privileges", blocenv.CodePVEPrivilegesMissing, "VM.Backup, VM.Snapshot", 2},
		{"a firewall nobody enabled", "/cluster/firewall/options", map[string]any{},
			"firewall", blocenv.CodePVEFirewallOff, "firewall", 3},
		{"a firewall that cannot be read", "/cluster/firewall/options", errors.New("reset"),
			"firewall", blocenv.CodePVECheckFailed, "/cluster/firewall/options", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			api, s := foundationRig()
			api.answers[c.path] = c.answer

			code, got := runFoundation(t, s)
			wantRefused(t, code, got, c.step, c.code)

			if msg := got.finished(c.step).Message; !strings.Contains(msg, c.says) {
				t.Errorf("the refusal %q does not say %q", msg, c.says)
			}

			if len(api.read) != c.reads {
				t.Errorf("the check read %q, want %d reads", api.read, c.reads)
			}
		})
	}
}

// TestAFoundationCheckNeedsTheBlocsConfig checks that a host with no bloc, a
// bloc with no config, and a config that names no Proxmox VE each stop the
// check before it reads anything.
func TestAFoundationCheckNeedsTheBlocsConfig(t *testing.T) {
	t.Parallel()

	for name, broken := range map[string]func(*foundationCheck){
		"no bloc": func(s *foundationCheck) { s.bloc = func() (string, error) { return "", errors.New("no enrollment") } },
		"no config": func(s *foundationCheck) {
			s.config = func(string) (*config.Config, error) { return nil, errors.New("no file") }
		},
		"no pve": func(s *foundationCheck) {
			s.dial = func(*config.Config) (leftover.Getter, error) { return nil, leftover.ErrConfig }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			api, s := foundationRig()
			broken(&s)

			code, got := runFoundation(t, s)
			wantRefused(t, code, got, blocStepRender, blocenv.CodePVEConfigMissing)

			if len(api.read) != 0 {
				t.Errorf("the check read %q", api.read)
			}
		})
	}
}
