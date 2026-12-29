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
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdBlacksmithRecordName is the record of the deployments Blacksmith's
// index named, which teardown.blacksmith deletes. It outlives Blacksmith,
// so a run after Blacksmith is gone still knows them.
const tdBlacksmithRecordName = "blacksmith-instances.json"

// tdBrokerTimeout is how long the read of Blacksmith's status may take.
const tdBrokerTimeout = 30 * time.Second

// tdBrokerStatusMax is the most of Blacksmith's status the step reads.
const tdBrokerStatusMax = 8 << 20

// brokerRecords reads what the teardown of Blacksmith needs from outside the
// bastion's genesis: the broker's exodus data, and its status page.
type brokerRecords interface {
	// exodus reads the exodus data of the kit's deployment in env.
	exodus(bloc, env, kit string) (map[string]any, error)

	// status reads the broker's /b/status page.
	status(ctx context.Context, req brokerRequest) ([]byte, error)
}

// brokerRequest is how to reach the broker's status page: the VM's address,
// the broker URL its exodus names, its credentials, and the CA of its TLS
// listener when it has one.
type brokerRequest struct {
	ip, url, user, pass, ca string
}

// blacksmith deletes the deployments Blacksmith made for its service
// instances, and then Blacksmith itself.
func (t teardownDeploy) blacksmith(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownBlacksmith, j)

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			return x.preflight(ctx, false, x.blacksmithSubject())
		})},
		{tdStepDeleteInstances, tdCoded(codeTeardownInstanceDeleteFailed, x.deleteInstances)},
		{tdStepTerminate, tdCoded(codeTeardownTerminateFailed, func(ctx context.Context) (string, int, error) {
			return x.terminate(ctx, x.blacksmithSubject())
		})},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, x.verifyBlacksmith)},
	})
}

// blacksmithRecord is the path of the record of Blacksmith's deployments.
func (x *teardownRun) blacksmithRecord() string {
	return filepath.Join(x.dir, tdBlacksmithRecordName)
}

// deleteInstances deletes each deployment the OCF director lists that
// Blacksmith's index names. It refuses, before it deletes anything, when the
// OCF director lists a deployment that neither the index nor an unwind verb
// names, since nothing says that deployment is the broker's to delete.
func (x *teardownRun) deleteInstances(ctx context.Context) (string, int, error) {
	known, err := x.knownInstances(ctx, tdStepDeleteInstances, codeTeardownInstanceDeleteFailed, true)
	if err != nil {
		return "", 0, err
	}

	var doomed, unknown []string

	for _, d := range x.ocfStrays() {
		if slices.Contains(known, d) {
			doomed = append(doomed, d)
		} else {
			unknown = append(unknown, d)
		}
	}

	if len(unknown) > 0 {
		return "", 0, mgmtenv.Refuse(codeTeardownInstanceDeleteFailed,
			"the OCF director lists %s, which neither Blacksmith's index nor an unwind verb names, so this verb deletes nothing; delete each one that is no longer needed with %s, or with genesis %s b --self --deployment=<deployment> delete-deployment, then retry",
			names(unknown), verbTeardownStray, x.ocf)
	}

	switch {
	case len(doomed) == 0:
		return "skipped, since the OCF director lists no deployment of a Blacksmith service instance", 0, nil
	case x.dry:
		return "dry run: would delete " + names(doomed) + " on the OCF director, and changed nothing", 0, nil
	}

	for _, d := range doomed {
		_, err = x.boshDo(ctx, tdStepDeleteInstances, x.ocfDirector(), "-n", "--deployment="+d, "delete-deployment")
		if err != nil {
			return "", 0, err
		}
	}

	listed, err := x.listNames(ctx, tdStepDeleteInstances, x.ocfDirector(), codeTeardownInstanceDeleteFailed)
	if err != nil {
		return "", 0, err
	}

	x.inv.ocf = listed

	var left []string

	for _, d := range doomed {
		if slices.Contains(listed, d) {
			left = append(left, d)
		}
	}

	if len(left) > 0 {
		return "", 0, mgmtenv.Refuse(codeTeardownInstanceDeleteFailed, "the OCF director still lists %s after delete-deployment; the job's log holds its output", names(left))
	}

	return "deleted the service instance deployments " + names(doomed) + " on the OCF director", 0, nil
}

// knownInstances are the deployments Blacksmith's index names, from the
// record and, while Blacksmith is up, from Blacksmith itself, for the step.
// With keep set, the record then keeps what Blacksmith names, except on a
// dry run. Each refusal has code.
func (x *teardownRun) knownInstances(ctx context.Context, step, code string, keep bool) ([]string, error) {
	known, err := readRecordNames(x.blacksmithRecord())
	if err != nil {
		return nil, stepFailed(err)
	}

	if !x.listed(x.blacksmithSubject()) {
		return known, nil
	}

	live, err := x.brokerInstances(ctx, step, code)
	if err != nil {
		return nil, err
	}

	if keep && !x.dry {
		err = addRecordNames(x.blacksmithRecord(), live)
		if err != nil {
			return nil, stepFailed(err)
		}
	}

	for _, d := range live {
		if !slices.Contains(known, d) {
			known = append(known, d)
		}
	}

	return known, nil
}

// brokerInstances are the deployments Blacksmith's index names, read from
// its status page on the VM the OCF director lists for it, for the step.
// Each refusal has code.
func (x *teardownRun) brokerInstances(ctx context.Context, step, code string) ([]string, error) {
	rows, err := x.list(ctx, step, x.ocfDirector(), code, "--deployment="+x.blacksmithSubject().dep, "instances")
	if err != nil {
		return nil, err
	}

	var ip string

	for _, r := range rows {
		if ips := splitIPs(rowString(r, "ips")); len(ips) > 0 {
			ip = ips[0]

			break
		}
	}

	if ip == "" {
		return nil, mgmtenv.Refuse(code, "the OCF director lists no address for %s, so Blacksmith's index cannot be read", x.blacksmithSubject().dep)
	}

	ex, err := x.t.broker.exodus(x.bloc, x.ocf, "blacksmith")
	if err != nil {
		return nil, vaultRefusal(err, mgmtenv.Refuse(code, "the exodus data of %s cannot be read from the bloc's vault", x.blacksmithSubject().dep))
	}

	req := brokerRequest{ip: ip}
	req.url, _ = ex["broker_url"].(string)
	req.user, _ = ex["broker_username"].(string)
	req.pass, _ = ex["broker_password"].(string)
	req.ca, _ = ex["blacksmith_ca"].(string)

	if req.url == "" || req.user == "" || req.pass == "" {
		return nil, mgmtenv.Refuse(code, "the exodus data of %s lacks one of broker_url, broker_username, and broker_password", x.blacksmithSubject().dep)
	}

	body, err := x.t.broker.status(ctx, req)
	if err != nil {
		return nil, mgmtenv.Refuse(code, "Blacksmith at %s does not answer its status page: %s", ip, quote(err.Error()))
	}

	return statusDeployments(body, code)
}

// statusDeployments are the deployment names of the instances on
// Blacksmith's status page: the name each index entry records, or, for an
// entry that records none, its plan and instance, as Blacksmith names them.
func statusDeployments(body []byte, code string) ([]string, error) {
	var status struct {
		Instances *map[string]struct {
			DeploymentName string `json:"deployment_name"`
			PlanID         string `json:"plan_id"`
		} `json:"instances"`
	}

	err := json.Unmarshal(body, &status)
	if err != nil || status.Instances == nil {
		return nil, mgmtenv.Refuse(code, "Blacksmith's status page holds no list of instances")
	}

	var out []string

	for id, e := range *status.Instances {
		switch {
		case e.DeploymentName != "":
			out = append(out, e.DeploymentName)
		case e.PlanID != "":
			out = append(out, e.PlanID+"-"+id)
		}
	}

	sort.Strings(out)

	return out, nil
}

// verifyBlacksmith asks the directors again, refuses while either lists
// Blacksmith or a deployment its index named, and then removes the
// Blacksmith service's marker and record, and the record of an update that
// failed.
func (x *teardownRun) verifyBlacksmith(ctx context.Context) (string, int, error) {
	if x.dry {
		return x.finish("", nil, nil)
	}

	err := x.verifyGone(ctx, x.blacksmithSubject())
	if err != nil {
		return "", 0, err
	}

	known, err := readRecordNames(x.blacksmithRecord())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	var left []string

	for _, d := range known {
		if !x.inv.ocfGone && slices.Contains(x.inv.ocf, d) {
			left = append(left, d)
		}
	}

	if len(left) > 0 {
		return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "the OCF director still lists %s", names(left))
	}

	return x.finish("no director lists "+x.blacksmithSubject().dep+" or a deployment its index named", []string{
		x.stateFile("services", x.ocf, "blacksmith.passed"),
		x.stateFile("services", x.ocf, serviceRecord("blacksmith")),
		x.stateFile("services", x.ocf, "gate-passed"),
		x.stateFile("services", x.ocf, updatePendingFile),
	}, nil)
}

// hostBrokerRecords reads the broker's exodus data from the bloc's vault and
// its status page over the network.
type hostBrokerRecords struct{}

func (hostBrokerRecords) exodus(bloc, env, kit string) (map[string]any, error) {
	client, err := vault.NewClientForBloc(bloc)
	if err != nil {
		return nil, fmt.Errorf("reach the vault of bloc %s: %w", bloc, err)
	}

	data, err := vault.NewSafe(client).GetAll("secret/exodus/" + env + "/" + kit)
	if err != nil {
		return nil, fmt.Errorf("read the exodus data of %s/%s: %w", env, kit, err)
	}

	return data, nil
}

func (hostBrokerRecords) status(ctx context.Context, req brokerRequest) ([]byte, error) {
	return brokerStatus(ctx, req, (&net.Dialer{}).DialContext)
}

// brokerStatus GETs the broker's /b/status page with its credentials. It
// dials the VM's address whatever host the broker URL names. With a CA, it
// talks TLS to port 443 and checks the broker's certificate against the CA
// for the URL's host; without one, it uses the broker URL as it is.
func brokerStatus(ctx context.Context, req brokerRequest, dial func(context.Context, string, string) (net.Conn, error)) ([]byte, error) {
	u, err := url.Parse(req.url)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("the broker URL is not a URL")
	}

	port := u.Port()
	if port == "" {
		port = "80"
	}

	transport := &http.Transport{Proxy: nil}

	if req.ca != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(req.ca)) {
			return nil, errors.New("the broker's CA is not a PEM certificate")
		}

		transport.TLSClientConfig = &tls.Config{RootCAs: pool, ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
		u.Scheme, port = "https", "443"
		u.Host = net.JoinHostPort(u.Hostname(), port)
	}

	addr := net.JoinHostPort(req.ip, port)
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, addr)
	}

	ctx, cancel := context.WithTimeout(ctx, tdBrokerTimeout)
	defer cancel()

	u.Path = "/b/status"

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("make the status request: %w", err)
	}

	r.SetBasicAuth(req.user, req.pass)

	resp, err := (&http.Client{Transport: transport}).Do(r)
	if err != nil {
		return nil, fmt.Errorf("GET /b/status from %s: %w", addr, err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /b/status from %s answered %d", addr, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, tdBrokerStatusMax))
	if err != nil {
		return nil, fmt.Errorf("read /b/status from %s: %w", addr, err)
	}

	return body, nil
}
