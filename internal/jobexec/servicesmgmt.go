package jobexec

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// verbServicesMgmtCreate deploys the mgmt tier's platform services through
// the bloc's mgmt director: SHIELD, Prometheus, Doomsday, Concourse, and the
// jumpbox, in that order.
const verbServicesMgmtCreate = "services.mgmt.create"

// envJumpboxUsers is the request variable that carries the jumpbox's
// logins: the standard base64 of a JSON list of users, each with a name
// and a list of ssh public keys, as blocenv.DecodeJumpboxUsers reads it.
// A request without it gives the jumpbox no logins, and a request that
// leaves a user out takes that user's login away on the jumpbox's next
// deploy.
const envJumpboxUsers = "OCFP_JUMPBOX_USERS"

// servicesApproleRoles are the approle roles, each with a policy of the
// same name, that the Doomsday and Concourse kits' setup-approle addons
// write.
var servicesApproleRoles = []string{"doomsday", "concourse", "genesis-pipelines"} //nolint:gochecknoglobals // the kits' fixed role names

// servicesShieldAdminUser is the name of SHIELD's admin, which the SHIELD
// step writes to the bloc's vault with a new password when the vault holds
// none.
const servicesShieldAdminUser = "admin"

// verbServicesMgmtUpdate deploys every service of the mgmt tier again, once
// services.mgmt.create built and checked the tier, so that a changed env or
// kit reaches it.
const verbServicesMgmtUpdate = "services.mgmt.update"

//nolint:gochecknoglobals // the verbs' registrations, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbServicesMgmtCreate, cancelBudget: servicesBudget, run: runServicesMgmtCreate})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbServicesMgmtUpdate, cancelBudget: servicesBudget, run: runServicesMgmtUpdate})
)

// servicesMgmtTier is the mgmt tier.
//
//nolint:gochecknoglobals // the tier's fixed description
var servicesMgmtTier = servicesTier{verb: verbServicesMgmtCreate, render: blocenv.RenderServicesMgmt, director: "mgmt"}

// servicesMgmtUpdateTier is the mgmt tier, for the update verb.
//
//nolint:gochecknoglobals // the tier's fixed description
var servicesMgmtUpdateTier = servicesTier{verb: verbServicesMgmtUpdate, render: blocenv.RenderServicesMgmt, director: "mgmt", update: true}

// servicesMgmtNames are the mgmt tier's steps, one per service, in order.
var servicesMgmtNames = []string{"shield", "prometheus", "doomsday", "concourse", "jumpbox"} //nolint:gochecknoglobals // the verb's fixed steps

// runServicesMgmtCreate deploys the mgmt tier's services onto the bloc of
// the host it runs on. It takes no arguments: the bloc comes from the
// host's enrollment, and the env files from the bloc config and vault.
func runServicesMgmtCreate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostServicesDeploy().create(ctx, servicesMgmtTier, servicesMgmtNames, j)
}

// runServicesMgmtUpdate deploys the mgmt tier's services again, onto the
// bloc of the host it runs on. It takes no arguments.
func runServicesMgmtUpdate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostServicesDeploy().create(ctx, servicesMgmtUpdateTier, servicesMgmtNames, j)
}

// checkMgmt checks the SHIELD buckets and that the host's vault token may
// write the approle roles, and returns what the preflight's summary says
// of them.
func (x *servicesRun) checkMgmt(ctx context.Context) (string, error) {
	buckets, err := x.checkShieldBuckets(ctx)
	if err != nil {
		return "", err
	}

	if !x.pending["doomsday"] && !x.pending["concourse"] {
		return buckets + ", and Doomsday and Concourse already passed, so no approle is written", nil
	}

	err = x.checkApprole(ctx)
	if err != nil {
		return "", err
	}

	return buckets + ", and the host's vault token may write the approle roles", nil
}

// blobstore reads the config of a blobstore of the bloc's vault, under the
// scope of envType, for kit.
func (x *servicesRun) blobstore(envType, kit string) (string, map[string]any, error) {
	base := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, envType, kit, "blobstores", "main")

	cfg, err := x.in.Vault.GetAll(base)
	if err != nil {
		return base, nil, mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the blobstore config at %s cannot be read from the bloc's vault; ocfp vault populate writes it", base)
	}

	return base, cfg, nil
}

// checkShieldBuckets checks that the artifacts store holds the bucket of
// each SHIELD blobstore config, on a bloc whose CF keeps its blobs there.
// A local-blobstore bloc has no such buckets, and the check is skipped.
func (x *servicesRun) checkShieldBuckets(ctx context.Context) (string, error) {
	cfBase, cf, err := x.blobstore(vault.OCFEnvType, "cf")
	if err != nil {
		return "", err
	}

	// A local-blobstore bloc has no artifacts store buckets for SHIELD
	// either.
	mode, _ := cf["mode"].(string)

	switch mode {
	case blocenv.CFBlobstoreLocal:
		msg := "the bloc keeps its CF blobs locally and has no artifacts store buckets for SHIELD, so the SHIELD buckets check is skipped"

		return msg, x.j.Log("stdout", msg)
	case blocenv.CFBlobstoreExternal:
	default:
		return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the CF blobstore config at %s names the mode %s, and the services know only %s and %s", cfBase, quote(mode), blocenv.CFBlobstoreLocal, blocenv.CFBlobstoreExternal)
	}

	var names []string

	for _, envType := range []string{vault.MgmtEnvType, vault.OCFEnvType} {
		base, cfg, err := x.blobstore(envType, "shield")
		if err != nil {
			return "", err
		}

		for _, k := range cfBlobstoreKeys {
			if s, _ := cfg[k].(string); s == "" {
				return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the SHIELD blobstore config at %s has no %s", base, k)
			}
		}

		creds, err := x.in.Vault.GetAll(base + "/creds")
		if err != nil {
			return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the SHIELD blobstore credentials at %s/creds cannot be read from the bloc's vault", base)
		}

		for _, k := range cfBlobstoreCredKeys {
			if s, _ := creds[k].(string); s == "" {
				return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the SHIELD blobstore credentials at %s/creds have no %s", base, k)
			}
		}

		bucket, _ := cfg["bucket"].(string)
		ca, _ := cfg["ca_cert"].(string)
		ep := artifacts.Endpoint{URL: cfg["endpoint"].(string), Host: cfg["host"].(string), Region: cfg["region"].(string), PathStyle: truthy(cfg["path_style"]), CACert: ca} //nolint:forcetypeassert // each was checked above
		keys := artifacts.Credentials{AccessKey: creds["access_key"].(string), SecretKey: creds["secret_key"].(string)}                                                       //nolint:forcetypeassert // each was checked above

		missing, err := x.s.missingBuckets(ctx, ep, keys, []string{bucket})
		if err != nil {
			return "", mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the artifacts store could not be asked for the SHIELD bucket %s: %s", bucket, quote(err.Error()))
		}

		names = append(names, missing...)
	}

	if len(names) > 0 {
		return "", mgmtenv.Refuse(blocenv.CodeServicesBucketsMissing, "the artifacts store lacks the SHIELD buckets %s; ocfp artifacts provision creates them", strings.Join(names, ", "))
	}

	return "the SHIELD buckets exist", nil
}

// servicesApprolePaths are the vault paths that the setup-approle addons
// write, each with the capabilities of which it needs one, or all of them
// when all is set.
type servicesApprolePath struct {
	path string
	caps []string
	all  bool
}

// approlePaths lists what setup-approle writes: the approle auth mount,
// which needs sudo, each role's policy, and each role.
func approlePaths() []servicesApprolePath {
	out := make([]servicesApprolePath, 0, 1+2*len(servicesApproleRoles))
	out = append(out, servicesApprolePath{path: "sys/auth/approle", caps: []string{"sudo", "update"}, all: true})

	for _, r := range servicesApproleRoles {
		out = append(out,
			servicesApprolePath{path: "sys/policies/acl/" + r, caps: []string{"create", "update"}},
			servicesApprolePath{path: "auth/approle/role/" + r, caps: []string{"create", "update"}},
		)
	}

	return out
}

// checkApprole refuses a host whose vault token may not write what the
// setup-approle addons write.
func (x *servicesRun) checkApprole(ctx context.Context) error {
	want := approlePaths()

	paths := make([]string, 0, len(want))
	for _, p := range want {
		paths = append(paths, p.path)
	}

	got, err := x.s.capabilities(ctx, x.in.Bloc, paths)
	if err != nil {
		return vaultRefusal(err, mgmtenv.Refuse(blocenv.CodeServicesPreflightFailed, "the bloc's vault could not be asked what the host's token may do: %s", quote(err.Error())))
	}

	var denied []string

	for _, p := range want {
		if !allows(got[p.path], p.caps, p.all) {
			denied = append(denied, p.path)
		}
	}

	if len(denied) > 0 {
		return mgmtenv.Refuse(blocenv.CodeServicesApproleDenied, "the host's vault token may not write %s, which the Doomsday and Concourse setup-approle addons write; the bastion's policy must allow them", strings.Join(denied, ", "))
	}

	return nil
}

// allows reports whether have grants one of want, or all of them when all
// is set. Root grants everything.
func allows(have, want []string, all bool) bool {
	if slices.Contains(have, "root") {
		return true
	}

	granted := func(c string) bool { return slices.Contains(have, c) }

	if all {
		return !slices.ContainsFunc(want, func(c string) bool { return !granted(c) })
	}

	return slices.ContainsFunc(want, granted)
}

// shieldAdmin writes SHIELD's admin login to the bloc's vault when the vault
// holds none, which the SHIELD kit reads. A login that cannot be read may
// still be there, and half a login is one that somebody has to mend, so both
// are refusals. It never reports the password.
func (x *servicesRun) shieldAdmin(_ context.Context, svc blocenv.RenderedService) error {
	p := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.MgmtEnvType, "shield", "admin")

	cur, err := x.in.Vault.GetAll(p)
	if err != nil && !errors.Is(err, vault.ErrSecretNotFound) {
		return vaultRefusal(err, mgmtenv.Refuse(svc.Code, "the bloc's vault does not read %s, which may hold SHIELD's admin login, so no new one was made: %s", p, quote(err.Error())))
	}

	user, _ := cur["username"].(string)
	pass, _ := cur["password"].(string)

	if user != "" && pass != "" {
		return x.j.Log("stdout", "the bloc's vault holds SHIELD's admin login at "+p)
	}

	if len(cur) > 0 && !vault.DeletedVersion(cur) {
		return mgmtenv.Refuse(svc.Code, "%s in the bloc's vault has no %s, so it is not a whole login for SHIELD's admin, and nothing was written over it; put the username and password that SHIELD uses there, and run this job again", p, missingKeys(user, pass))
	}

	pass, err = x.s.password()
	if err != nil {
		return mgmtenv.Refuse(svc.Code, "a password for SHIELD's admin could not be made")
	}

	err = x.s.writeSecret(x.in.Bloc, p, map[string]any{"username": servicesShieldAdminUser, "password": pass})
	if err != nil {
		return vaultRefusal(err, mgmtenv.Refuse(svc.Code, "SHIELD's admin login could not be written to %s in the bloc's vault", p))
	}

	return x.j.Log("stdout", fmt.Sprintf("wrote SHIELD's admin login, the user %s and a new password, to %s", servicesShieldAdminUser, p))
}

// missingKeys names the keys of a login that hold nothing.
func missingKeys(user, pass string) string {
	switch {
	case user != "":
		return "password"
	case pass != "":
		return "username"
	}

	return "username or password"
}

// randomPassword is 32 bytes from the system's random source, as unpadded
// URL-safe base64.
func randomPassword() (string, error) {
	b := make([]byte, 32)

	_, err := rand.Read(b)
	if err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(b), nil
}
