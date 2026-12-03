package jobexec

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// verbVaultMgmtCreate deploys the bloc's mgmt vault through its mgmt
// director.
const verbVaultMgmtCreate = "vault.mgmt.create"

// vaultMgmtBudget is how long vault.mgmt.create has to stop once a cancel
// arrives. Genesis gets an interrupt and most of it to stop the deploy.
const vaultMgmtBudget = 90 * time.Second

// vaultSealTimeout bounds one node's seal status read.
const vaultSealTimeout = 5 * time.Second

// vaultSealMax bounds the seal status body that the read takes.
const vaultSealMax = 64 << 10

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbVaultMgmtCreate, cancelBudget: vaultMgmtBudget, run: runVaultMgmtCreate})

// sealState is what a vault node's sys/seal-status says of it.
type sealState struct {
	Initialized bool `json:"initialized"`
	Sealed      bool `json:"sealed"`
}

// vaultNode is one node of the mgmt vault deployment.
type vaultNode struct {
	instance, ip string
}

// vaultCreate is the vault.mgmt.create verb, with what it reads from its
// host made explicit.
type vaultCreate struct {
	blocDeploy

	// seal reads the seal status of the node at ip, which needs no token.
	seal func(ctx context.Context, ip string) (sealState, error)
}

// vaultKind is the vault verb's part in the shared steps.
func vaultKind() blocKind {
	return blocKind{
		verb: verbVaultMgmtCreate, state: "vault", render: blocenv.RenderVault,
		configMissing: blocenv.CodeVaultConfigMissing, handEdited: blocenv.CodeVaultEnvHandEdited,
		busy: blocenv.CodeVaultEnvBusy, mgmtDown: blocenv.CodeVaultMgmtDown,
	}
}

// vaultRun is one run of the vault verb.
type vaultRun struct {
	*blocRun

	seal func(ctx context.Context, ip string) (sealState, error)
}

// create deploys the mgmt vault and checks that every node answers. It
// leaves the vault uninitialized, since its unseal keys are not this
// verb's to hold.
func (v vaultCreate) create(ctx context.Context, j Job) (int, error) {
	x := &vaultRun{blocRun: newBlocRun(v.blocDeploy, vaultKind(), j), seal: v.seal}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, x.render},
		{blocStepPreflight, x.preflight},
		{blocStepSecrets, x.secrets},
		{blocStepDeploy, x.deploy},
		{blocStepGate, x.gate},
	})
}

// preflight claims the env, writes the env file, and refuses when the
// vault is deployed and any node of it is initialized, since a deploy
// rolls each node and every one comes back sealed.
func (x *vaultRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	written, err := x.writeEnvFile(ctx, blocStepPreflight)
	if err != nil {
		return "", 0, err
	}

	nodes, code, err := x.nodes(ctx, blocStepPreflight)
	if err != nil || code != 0 {
		return "", code, err
	}

	for _, n := range nodes {
		s, err := x.seal(ctx, n.ip)
		if err != nil {
			werr := x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: blocStepPreflight, Message: fmt.Sprintf(
				"vault node %s does not report its seal status, so the deploy goes on as for a node that serves no vault", n.instance)})
			if werr != nil {
				return "", 0, werr
			}

			continue
		}

		if s.Initialized {
			return "", 0, mgmtenv.Refuse(blocenv.CodeVaultInitialized,
				"vault node %s of %s is already initialized, and a deploy would roll it and leave it sealed", n.instance, x.rendered.Deployment)
		}
	}

	if len(nodes) == 0 {
		return fmt.Sprintf("the mgmt director answers and %s is not deployed yet, and %s", x.rendered.Deployment, written), 0, nil
	}

	return fmt.Sprintf("the mgmt director answers and no node of %s is initialized, and %s", x.rendered.Deployment, written), 0, nil
}

// gate checks that the deployment has nodes and that every node reports
// its seal status. It records the counts as step_progress events, whose
// messages read nodes=<n>, initialized=<n>, and sealed=<n>.
func (x *vaultRun) gate(ctx context.Context) (string, int, error) {
	nodes, code, err := x.nodes(ctx, blocStepGate)
	if err != nil {
		return "", 0, err
	}

	if code != 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultGateFailed, "genesis bosh for the env exited %d while listing the vault's nodes", code)
	}

	if len(nodes) == 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeVaultGateFailed, "the mgmt director lists no node of %s", x.rendered.Deployment)
	}

	var initialized, sealed int

	for _, n := range nodes {
		s, err := x.seal(ctx, n.ip)
		if err != nil {
			return "", 0, mgmtenv.Refuse(blocenv.CodeVaultGateFailed, "vault node %s does not report its seal status", n.instance)
		}

		if s.Initialized {
			initialized++
		}

		if s.Sealed {
			sealed++
		}
	}

	for _, kv := range [][2]string{
		{"nodes", strconv.Itoa(len(nodes))},
		{"initialized", strconv.Itoa(initialized)},
		{"sealed", strconv.Itoa(sealed)},
	} {
		err = x.j.Emit(progress.Event{Kind: progress.EventStepProgress, Step: blocStepGate, Message: kv[0] + "=" + kv[1]})
		if err != nil {
			return "", 0, err
		}
	}

	return fmt.Sprintf("all %d nodes of %s answer, %d initialized and %d sealed", len(nodes), x.rendered.Deployment, initialized, sealed), 0, nil
}

// nodes lists the vault deployment's nodes through genesis, or none when
// the mgmt director has no such deployment yet. A genesis run that exits
// other than 0 returns its exit code.
func (x *vaultRun) nodes(ctx context.Context, step string) ([]vaultNode, int, error) {
	deployments, code, err := x.boshList(ctx, step, "deployments")
	if err != nil || code != 0 {
		return nil, code, err
	}

	if !slices.ContainsFunc(deployments, func(r map[string]any) bool { return rowString(r, "name") == x.rendered.Deployment }) {
		return nil, 0, nil
	}

	vms, code, err := x.boshList(ctx, step, "vms")
	if err != nil || code != 0 {
		return nil, code, err
	}

	var nodes []vaultNode

	for _, r := range vms {
		for _, ip := range splitIPs(rowString(r, "ips")) {
			if net.ParseIP(ip) != nil {
				nodes = append(nodes, vaultNode{instance: rowString(r, "instance"), ip: ip})

				break
			}
		}
	}

	return nodes, 0, nil
}

// runVaultMgmtCreate deploys the bloc's mgmt vault from the host it runs
// on. It takes no arguments: the bloc comes from the host's enrollment,
// and the env file from the bloc config and the bloc's vault.
func runVaultMgmtCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostVaultCreate().create(ctx, j)
}

// hostVaultCreate is the verb against the host it runs on.
func hostVaultCreate() vaultCreate {
	return vaultCreate{
		blocDeploy: hostBlocDeploy(vaultMgmtBudget, func(bloc string) (blocenv.Inputs, error) {
			return hostBlocInputs(bloc, "", "", "", blocenv.CodeVaultConfigMissing)
		}),
		seal: hostSealStatus,
	}
}

// hostSealStatus reads sys/seal-status from the vault node at ip. The
// endpoint needs no token and says only whether the node is initialized
// and sealed, so the read sends no credential. The node's certificate is
// signed by a CA that this host has no copy of before the vault is up, so
// the read does not check it; nothing it learns is secret, and a forged
// answer can at most make the preflight refuse or let a deploy go on that
// the operator asked for.
func hostSealStatus(ctx context.Context, ip string) (sealState, error) {
	ctx, cancel := context.WithTimeout(ctx, vaultSealTimeout)
	defer cancel()

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // see above
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(ip, "443")+"/v1/sys/seal-status", nil)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return sealState{}, fmt.Errorf("seal status: %w", errors.New(resp.Status))
	}

	var s sealState

	err = json.NewDecoder(io.LimitReader(resp.Body, vaultSealMax)).Decode(&s)
	if err != nil {
		return sealState{}, fmt.Errorf("seal status: %w", err)
	}

	return s, nil
}
