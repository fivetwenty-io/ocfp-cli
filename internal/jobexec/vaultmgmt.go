package jobexec

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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

	// Threshold is how many shares unseal the node, and Shares how many
	// the vault's key was split into.
	Threshold int `json:"t"`
	Shares    int `json:"n"`
}

// vaultNode is one node of the mgmt vault deployment.
type vaultNode struct {
	instance, ip string
}

// vaultCreate is the vault.mgmt.create verb, with what it reads from its
// host made explicit.
type vaultCreate struct {
	blocDeploy

	// seal reads the seal status of the vault node at addr, which needs no
	// token, and checks the node's certificate against the vault's CA in
	// caPEM.
	seal sealReader
}

// sealReader reads the seal status of the vault node at addr, checking its
// certificate against the CA in caPEM.
type sealReader func(ctx context.Context, caPEM []byte, addr string) (sealState, error)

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

	seal sealReader

	// ca is the vault's CA certificate, once a step has read it.
	ca []byte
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
		s, err := x.sealOf(ctx, n.ip)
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
		s, err := x.sealOf(ctx, n.ip)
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

// sealOf reads the seal status of the vault node at ip, on the port the
// vault serves its API on, checking the node's certificate against the
// vault's CA.
func (x *vaultRun) sealOf(ctx context.Context, ip string) (sealState, error) {
	if x.ca == nil {
		ca, err := vaultCA(x.in.Vault, x.rendered.SecretsBase)
		if err != nil {
			return sealState{}, err
		}

		x.ca = ca
	}

	return x.seal(ctx, x.ca, net.JoinHostPort(ip, vaultAPIPort))
}

// vaultAPIPort is the port each vault node serves its API on.
const vaultAPIPort = "443"

// vaultCA reads the vault's CA certificate from the bloc's vault, where
// Genesis keeps it under the env's secrets. A certificate is public, so
// reading it reads no secret.
func vaultCA(v blocenv.VaultReader, base string) ([]byte, error) {
	data, err := v.GetAll(base + "/certs/ca")
	if err != nil {
		return nil, errors.New("the vault's CA certificate cannot be read from the bloc's vault")
	}

	pem, ok := data["certificate"].(string)
	if !ok || pem == "" {
		return nil, errors.New("the bloc's vault holds no CA certificate for the vault")
	}

	return []byte(pem), nil
}

// hostSealStatus reads sys/seal-status from the vault node at addr. The
// endpoint needs no token and says only whether the node is initialized
// and sealed, and how many shares its seal has, so the read sends no
// credential. The node's certificate must chain to the vault's own CA in
// caPEM, which Genesis made for this vault alone. Its names are the
// vault's domain and the loopback address, never the node's own address,
// so the chain is what the read checks.
func hostSealStatus(ctx context.Context, caPEM []byte, addr string) (sealState, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return sealState{}, errors.New("seal status: the vault's CA certificate is not PEM")
	}

	ctx, cancel := context.WithTimeout(ctx, vaultSealTimeout)
	defer cancel()

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks the chain against the vault's own CA
			VerifyConnection:   func(cs tls.ConnectionState) error { return verifyChain(roots, cs) },
		},
	}}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+"/v1/sys/seal-status", nil)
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

// verifyChain checks that the peer's certificate chains to roots.
func verifyChain(roots *x509.CertPool, cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the vault node sent no certificate")
	}

	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}

	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return fmt.Errorf("the vault node's certificate does not chain to the vault's CA: %w", err)
	}

	return nil
}
