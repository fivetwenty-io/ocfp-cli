package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

const (
	pveVMs    = "/cluster/resources"
	pveRights = "/access/permissions"

	// pveSecret is in what the fake cluster's server says when a read fails.
	pveSecret = "SERVER-SAID-TOKEN"
)

// pveAnswers is a cluster that answers each path with JSON, and fails the
// read of a path it does not hold.
type pveAnswers map[string]string

func (a pveAnswers) GetCtx(ctx context.Context, path string, _ map[string]interface{}) (interface{}, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	body, ok := a[path]
	if !ok {
		return nil, errors.New("500 " + pveSecret + " at 192.0.2.4")
	}

	var out interface{}

	err := json.Unmarshal([]byte(body), &out)

	return out, err
}

func (a pveAnswers) open() (leftover.Getter, error) { return a, nil }

// noVMs is a cluster without a VM, whose token may see all of them.
func noVMs() pveAnswers {
	return pveAnswers{pveVMs: `[]`, pveRights: `{"/vms":{"VM.Audit":1}}`}
}

// oldDirector is a cluster that still lists env's director, on a node that
// is down.
func oldDirector(env string) pveAnswers {
	return pveAnswers{
		pveVMs: `[{"type":"qemu","node":"pve2","vmid":3200,"status":"unknown","tags":"bosh-cpi;deployment--` + env + `-bosh;director--bosh-init"},
			{"type":"qemu","node":"pve1","vmid":3300,"status":"running","tags":"deployment--` + env + `-openbao"}]`,
		pveRights: `{"/vms":{"VM.Audit":1}}`,
	}
}

func refusalReason(t *testing.T, err error, code string) string {
	t.Helper()

	wantMgmtRefusal(t, err, code)

	var r *mgmtenv.Refusal

	errors.As(err, &r)

	if strings.Contains(r.Reason, pveSecret) {
		t.Errorf("the refusal %q repeats what the server said", r.Reason)
	}

	if !strings.Contains(r.Reason, "Nothing was changed") || !strings.Contains(r.Reason, "docs/deployment-records.md") {
		t.Errorf("the refusal %q lacks that nothing changed, or where to read on", r.Reason)
	}

	return r.Reason
}

// The old director's node is down, so nothing answers at its address, and
// its state is gone. A create-env would build a second one.
func TestPreflightRefusesASecondDirectorWhileTheOldVMIsLeft(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	p.pve = oldDirector(testMgmtEnv).open
	marker := p.paths.deployed()
	put(t, marker, "", time.Hour)

	_, err := p.plan(t.Context())

	reason := refusalReason(t, err, mgmtenv.CodeVMExists)
	if !strings.Contains(reason, "VM 3200 on node pve2") || strings.Contains(reason, "3300") {
		t.Errorf("the refusal %q does not name the director's VM alone", reason)
	}

	entries, _ := os.ReadDir(p.paths.state)
	if len(entries) != 1 {
		t.Errorf("a refused run left %d entries in its state directory, want its marker alone", len(entries))
	}
}

// A Proxmox VE that did not say is never one without the VM.
func TestPreflightRefusesWhenProxmoxDoesNotSay(t *testing.T) {
	t.Parallel()

	for name, open := range map[string]func() (leftover.Getter, error){
		"no client":       func() (leftover.Getter, error) { return nil, errors.New(pveSecret) },
		"no list":         pveAnswers{pveRights: `{"/vms":{"VM.Audit":1}}`}.open,
		"an empty answer": pveAnswers{pveVMs: `null`, pveRights: `{"/vms":{"VM.Audit":1}}`}.open,
		"no rights":       pveAnswers{pveVMs: `[]`}.open,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _ := preflightAt(t)
			p.pve = open

			_, err := p.plan(t.Context())
			refusalReason(t, err, mgmtenv.CodeVMUnknown)
		})
	}
}

// A token that may not see every VM still builds a first director, and the
// run says what it could not check.
func TestPreflightWarnsWhenTheTokenCannotSeeEveryVM(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	p.pve = pveAnswers{pveVMs: `[]`, pveRights: `{}`}.open

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if plan.resume || len(plan.deployArgs) != 0 || !strings.Contains(plan.warning, "VM.Audit") {
		t.Errorf("plan = %+v, want a plain deploy with a warning", plan)
	}

	p, _ = preflightAt(t)

	plan, err = p.plan(t.Context())
	if err != nil || plan.warning != "" {
		t.Errorf("a token that sees every VM: plan = %+v, %v, want no warning", plan, err)
	}
}

// A failed first deploy leaves its VM and its state, and must be able to
// run again, whatever Proxmox VE says.
func TestPreflightNeverAsksProxmoxAboutADirectorWithState(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	p.pve = func() (leftover.Getter, error) {
		t.Error("the run asked Proxmox VE")

		return oldDirector(testMgmtEnv), nil
	}
	put(t, filepath.Join(p.paths.cache(), testMgmtEnv+"-state.json"), `{"current_vm_cid":"vm-3200"}`, 0)

	_, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
}

// A canceled job is not a Proxmox VE that did not answer.
func TestPreflightPassesOnACancelWhileItAsksProxmox(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t)
	ctx, cancel := context.WithCancel(t.Context())
	p.pve = func() (leftover.Getter, error) {
		cancel()

		return noVMs(), nil
	}

	_, err := p.plan(ctx)

	var r *mgmtenv.Refusal
	if !errors.Is(err, context.Canceled) || errors.As(err, &r) {
		t.Errorf("err = %v, want the cancel and no refusal", err)
	}
}
