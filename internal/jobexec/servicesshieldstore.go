package jobexec

import (
	"bytes"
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
	"path"
	"strconv"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// shieldAgentPort is the port of the SHIELD agent on SHIELD's own VM,
// which runs the store's plugin. It is the shield-agent job's default.
const shieldAgentPort = "5444"

// shieldAPIPort is the port of SHIELD's API, the core job's default.
const shieldAPIPort = "443"

// shieldWebdavPort and shieldWebdavUser are the TLS port and the login of
// the webdav store that the SHIELD kit's webdav-store feature runs on
// SHIELD's VM. They are the kit's defaults, which the env file keeps.
const (
	shieldWebdavPort = "9443"
	shieldWebdavUser = "shield"
)

// shieldTimeout bounds each call to SHIELD's API.
const shieldTimeout = 30 * time.Second

// shieldSessionHeader carries the session that SHIELD's login returns.
const shieldSessionHeader = "X-Shield-Session"

// shieldExodusKeys are what the store step reads from SHIELD's exodus. The
// ocfp feature of the SHIELD kit writes each of them.
var shieldExodusKeys = []string{"agent_ip", "ca_cert", "admin_username", "admin_password"} //nolint:gochecknoglobals // the kit's fixed exodus keys

// shieldStoreSpec is a global SHIELD store, as SHIELD's API takes it.
type shieldStoreSpec struct {
	Name      string         `json:"name"`
	Summary   string         `json:"summary"`
	Agent     string         `json:"agent"`
	Plugin    string         `json:"plugin"`
	Threshold int64          `json:"threshold"`
	Config    map[string]any `json:"config"`

	// about says what the store is, for the step's log. It never holds a
	// credential.
	about string
}

// shieldStore registers SHIELD's store, once SHIELD's deploy succeeds. On a
// bloc whose CF keeps its blobs in the artifacts store, the store is the s3
// plugin on the mgmt scope's SHIELD bucket. A local-blobstore bloc has no
// bucket, so its SHIELD env file turns on the kit's webdav-store feature,
// and the store is the webdav plugin on that store. Either way the agent
// on SHIELD's own VM runs the plugin. A rerun updates the store of the
// same name in place, so that rotated credentials reach it. It never
// reports a credential's value.
func (x *servicesRun) shieldStore(ctx context.Context, svc blocenv.RenderedService) error {
	cfBase := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.OCFEnvType, "cf", "blobstores", "main")

	cf, err := x.in.Vault.GetAll(cfBase)
	if err != nil {
		return mgmtenv.Refuse(svc.Code, "the CF blobstore config at %s cannot be read from the bloc's vault", cfBase)
	}

	mode, _ := cf["mode"].(string)

	switch mode {
	case blocenv.CFBlobstoreLocal, blocenv.CFBlobstoreExternal:
	default:
		return mgmtenv.Refuse(svc.Code, "the CF blobstore config at %s names the mode %s, and the services know only %s and %s", cfBase, quote(mode), blocenv.CFBlobstoreLocal, blocenv.CFBlobstoreExternal)
	}

	exodus := path.Join(vault.SecretPrefix, "exodus", svc.Env, "shield")

	ex, err := x.in.Vault.GetAll(exodus)
	if err != nil {
		return mgmtenv.Refuse(svc.Code, "SHIELD's exodus at %s cannot be read from the bloc's vault", exodus)
	}

	vals := map[string]string{}

	for _, k := range shieldExodusKeys {
		s, _ := ex[k].(string)
		if s == "" {
			return mgmtenv.Refuse(svc.Code, "SHIELD's exodus has no %s, which the SHIELD kit's ocfp feature writes", k)
		}

		vals[k] = s
	}

	store := x.shieldS3Store
	if mode == blocenv.CFBlobstoreLocal {
		store = x.shieldWebdavStore
	}

	spec, err := store(svc, vals["agent_ip"])
	if err != nil {
		return err
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(vals["ca_cert"])) {
		return mgmtenv.Refuse(svc.Code, "SHIELD's exodus ca_cert holds no PEM certificate")
	}

	tr := &http.Transport{
		DialContext:     x.s.shieldDial,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	defer tr.CloseIdleConnections()

	api := shieldAPI{
		c:    &http.Client{Transport: tr, Timeout: shieldTimeout},
		base: "https://" + net.JoinHostPort(vals["agent_ip"], shieldAPIPort),
		code: svc.Code,
	}

	err = api.login(ctx, vals["admin_username"], vals["admin_password"])
	if err != nil {
		return err
	}
	defer api.logout(ctx)

	verb, err := api.putStore(ctx, spec)
	if err != nil {
		return err
	}

	return x.j.Log("stdout", fmt.Sprintf("%s the SHIELD store %s, %s, run by the agent on SHIELD's VM", verb, spec.Name, spec.about))
}

// shieldWebdavStore is the webdav store that the SHIELD kit's webdav-store
// feature runs on SHIELD's VM, with the password the kit generates in
// SHIELD's secrets.
func (x *servicesRun) shieldWebdavStore(svc blocenv.RenderedService, agentIP string) (shieldStoreSpec, error) {
	p := svc.SecretsBase + "/webdav"

	secret, err := x.in.Vault.GetAll(p)

	password, _ := secret["password"].(string)
	if err != nil || password == "" {
		return shieldStoreSpec{}, mgmtenv.Refuse(svc.Code, "SHIELD's webdav store has no password at %s:password, which the SHIELD kit's webdav-store feature generates", p)
	}

	u := "https://" + net.JoinHostPort(agentIP, shieldWebdavPort)

	return shieldStoreSpec{
		Name:    svc.Deployment + "-webdav",
		Summary: "The webdav store on SHIELD's own VM, which the services deploy registers",
		Agent:   net.JoinHostPort(agentIP, shieldAgentPort),
		Plugin:  "webdav",
		Config: map[string]any{
			"url": u, "username": shieldWebdavUser, "password": password,
			// SHIELD's webdav plugin takes no CA of its own, and the store
			// serves the kit's server certificate, which the kit's own CA
			// signs, so it is reached without verifying it.
			"skip_ssl_validation": true,
		},
		about: "the webdav store on SHIELD's VM at " + u,
	}, nil
}

// shieldS3Store is the s3 store on the mgmt scope's SHIELD bucket, from the
// bloc's vault, which the preflight checked.
func (x *servicesRun) shieldS3Store(svc blocenv.RenderedService, agentIP string) (shieldStoreSpec, error) {
	base := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.MgmtEnvType, "shield", "blobstores", "main")

	cfg, err := x.in.Vault.GetAll(base)
	if err != nil {
		return shieldStoreSpec{}, mgmtenv.Refuse(svc.Code, "the SHIELD blobstore config at %s cannot be read from the bloc's vault", base)
	}

	creds, err := x.in.Vault.GetAll(base + "/creds")
	if err != nil {
		return shieldStoreSpec{}, mgmtenv.Refuse(svc.Code, "the SHIELD blobstore credentials at %s/creds cannot be read from the bloc's vault", base)
	}

	str := func(m map[string]any, at, k string) (string, error) {
		s, _ := m[k].(string)
		if s == "" {
			return "", mgmtenv.Refuse(svc.Code, "the SHIELD blobstore config at %s has no %s", at, k)
		}

		return s, nil
	}

	conf := map[string]any{"signature_version": "4"}

	for _, k := range []struct{ from, to string }{{"endpoint", "s3_host"}, {"region", "region"}, {"bucket", "bucket"}} {
		s, err := str(cfg, base, k.from)
		if err != nil {
			return shieldStoreSpec{}, err
		}

		conf[k.to] = s
	}

	for _, k := range []struct{ from, to string }{{"access_key", "access_key_id"}, {"secret_key", "secret_access_key"}} {
		s, err := str(creds, base+"/creds", k.from)
		if err != nil {
			return shieldStoreSpec{}, err
		}

		conf[k.to] = s
	}

	// SHIELD's s3 plugin takes no CA of its own, so a store behind the
	// artifacts store's private CA is reached without verifying it.
	ca, _ := cfg["ca_cert"].(string)
	conf["skip_ssl_validation"] = ca != ""

	bucket, _ := conf["bucket"].(string)

	return shieldStoreSpec{
		Name:    bucket,
		Summary: "The bloc's artifacts store bucket " + bucket + ", which the services deploy registers",
		Agent:   net.JoinHostPort(agentIP, shieldAgentPort),
		Plugin:  "s3",
		Config:  conf,
		about:   "the s3 plugin on the bucket " + bucket,
	}, nil
}

// shieldAPI is a session with SHIELD's API.
type shieldAPI struct {
	c       *http.Client
	base    string
	code    string
	session string
}

// shieldError is the body of SHIELD's refusals.
type shieldError struct {
	Error string `json:"error"`
}

// call sends one request, decodes a 200's body into out when out is set,
// and returns the answer's headers. Any other status leaves as a
// shieldStatusError that names SHIELD's error.
func (a *shieldAPI) call(ctx context.Context, method, p string, in, out any) (http.Header, error) {
	var body io.Reader

	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, mgmtenv.Refuse(a.code, "the request to SHIELD's %s could not be encoded", p)
		}

		body = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, a.base+p, body)
	if err != nil {
		return nil, mgmtenv.Refuse(a.code, "the request to SHIELD's %s could not be made", p)
	}

	req.Header.Set("Accept", "application/json")

	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if a.session != "" {
		req.Header.Set(shieldSessionHeader, a.session)
	}

	resp, err := a.c.Do(req)
	if err != nil {
		return nil, mgmtenv.Refuse(a.code, "SHIELD's API at %s could not be reached: %s", a.base, quote(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, mgmtenv.Refuse(a.code, "SHIELD's answer to %s %s could not be read", method, p)
	}

	if resp.StatusCode != http.StatusOK {
		var e shieldError

		_ = json.Unmarshal(data, &e)

		return resp.Header, shieldStatusError{status: resp.StatusCode, msg: e.Error}
	}

	if out != nil {
		err = json.Unmarshal(data, out)
		if err != nil {
			return nil, mgmtenv.Refuse(a.code, "SHIELD's answer to %s %s is not the JSON it documents", method, p)
		}
	}

	return resp.Header, nil
}

// shieldStatusError is a status other than 200 from SHIELD's API.
type shieldStatusError struct {
	status int
	msg    string
}

func (e shieldStatusError) Error() string {
	if e.msg == "" {
		return strconv.Itoa(e.status)
	}

	return fmt.Sprintf("%d, %s", e.status, quote(e.msg))
}

// refused turns a call's error into the step's refusal, saying what was
// asked.
func (a *shieldAPI) refused(err error, what string) error {
	var se shieldStatusError
	if !errors.As(err, &se) {
		return err
	}

	return mgmtenv.Refuse(a.code, "SHIELD %s: %s", what, se.Error())
}

// login opens a session as user.
func (a *shieldAPI) login(ctx context.Context, user, pass string) error {
	h, err := a.call(ctx, http.MethodPost, "/v2/auth/login", map[string]string{"username": user, "password": pass}, nil)
	if err != nil {
		return a.refused(err, "refused the admin login from its exodus")
	}

	a.session = h.Get(shieldSessionHeader)
	if a.session == "" {
		return mgmtenv.Refuse(a.code, "SHIELD's login answered with no session")
	}

	return nil
}

// logout ends the session, as far as SHIELD answers.
func (a *shieldAPI) logout(ctx context.Context) {
	_, _ = a.call(ctx, http.MethodGet, "/v2/auth/logout", nil, nil)
}

// putStore makes the global store of spec's name, or updates the one that
// exists, and says which it did.
func (a *shieldAPI) putStore(ctx context.Context, spec shieldStoreSpec) (string, error) {
	var found []struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	}

	q := url.Values{"name": {spec.Name}, "exact": {"t"}}

	_, err := a.call(ctx, http.MethodGet, "/v2/global/stores?"+q.Encode(), nil, &found)
	if err != nil {
		return "", a.refused(err, "could not list its global stores")
	}

	for _, s := range found {
		if s.Name != spec.Name || s.UUID == "" {
			continue
		}

		_, err = a.call(ctx, http.MethodPut, "/v2/global/stores/"+url.PathEscape(s.UUID), spec, nil)
		if err != nil {
			return "", a.refused(err, "could not update the store "+spec.Name)
		}

		return "updated", nil
	}

	_, err = a.call(ctx, http.MethodPost, "/v2/global/stores", spec, nil)
	if err != nil {
		return "", a.refused(err, "could not create the store "+spec.Name)
	}

	return "registered", nil
}
