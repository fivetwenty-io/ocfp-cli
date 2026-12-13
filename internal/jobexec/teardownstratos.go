package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// The org and space the Stratos addon deploys into, and the state directory
// of its gate marker.
const (
	tdStratosOrg   = "system"
	tdStratosSpace = "stratos"
	tdStratosState = "stratos"
)

// tdStratosRecordName is the record of the managed service instances
// teardown.stratos deleted, by GUID. Blacksmith names each deployment it
// makes for one after its GUID, so the verify and the later verbs' order
// checks find a deployment that is still going away.
const tdStratosRecordName = "stratos-instances.json"

// stratos deletes the Stratos app and then its database service instances
// through CF, while CF and Blacksmith are both still up, so that Blacksmith
// removes the deployment it made for the database.
func (t teardownDeploy) stratos(ctx context.Context, j Job) (int, error) {
	x := t.newRun(verbTeardownStratos, j)
	defer x.closeCF()

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, func(ctx context.Context) (string, int, error) {
			return x.preflight(ctx, false)
		})},
		{tdStepDeleteApp, tdCoded(codeTeardownAppDeleteFailed, x.deleteStratosApps)},
		{tdStepDeleteDatabase, tdCoded(codeTeardownServiceDeleteFailed, x.deleteStratosServices)},
		{tdStepVerify, tdCoded(codeTeardownVerifyFailed, x.verifyStratos)},
	})
}

// stratosMarker is the Stratos gate marker.
func (x *teardownRun) stratosMarker() string {
	return x.stateFile(tdStratosState, x.ocf, "gate-passed")
}

// stratosWork is what is left of Stratos: its gate marker, and each
// deployment the OCF director lists for a database instance it deleted.
func (x *teardownRun) stratosWork() ([]string, error) {
	var out []string

	held, err := fileExists(x.stratosMarker())
	if err != nil {
		return nil, stepFailed(err)
	}

	if held {
		out = append(out, "the Stratos gate marker "+x.stratosMarker())
	}

	deps, err := x.stratosDeps()
	if err != nil {
		return nil, err
	}

	return append(out, prefixAll("Stratos's database deployment ", deps)...), nil
}

// stratosDeps are the deployments the OCF director lists for the database
// instances teardown.stratos deleted.
func (x *teardownRun) stratosDeps() ([]string, error) {
	guids, err := readRecordNames(filepath.Join(x.dir, tdStratosRecordName))
	if err != nil {
		return nil, stepFailed(err)
	}

	var out []string

	if x.inv.ocfGone {
		return nil, nil
	}

	for _, d := range x.inv.ocf {
		for _, g := range guids {
			if strings.HasSuffix(d, "-"+g) {
				out = append(out, d)

				break
			}
		}
	}

	return out, nil
}

// cfReady logs the run in to CF the first time a step needs it. The run's
// end closes what the login opened.
func (x *teardownRun) cfReady(ctx context.Context) error {
	if x.cfr != nil {
		return nil
	}

	r := x.t.cf().newRun(x.verb, x.j)
	x.cfr = r

	_, code, err := r.render(ctx)
	if err == nil && code == 0 {
		_, code, err = r.login(ctx)
	}

	if err == nil && code != 0 {
		err = stepFailed(fmt.Errorf("the CF login exited %d", code))
	}

	return err
}

// closeCF closes the run's CF login, if it has one.
func (x *teardownRun) closeCF() {
	if x.cfr != nil {
		x.cfr.close()
	}
}

// cfResource is one entry of a CF API list.
type cfResource struct {
	GUID string `json:"guid"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// cfList runs `cf curl path` for step and returns the resources it lists.
// A CF that answers with errors, or with no list, is a refusal with code.
func (x *teardownRun) cfList(ctx context.Context, step, code, path string) ([]cfResource, error) {
	var buf boundedBuffer

	exit, err := x.cfr.cfCmd(ctx, step, &buf, "curl", path)
	if err != nil {
		return nil, err
	}

	if exit != 0 {
		return nil, mgmtenv.Refuse(code, "cf curl %s exited %d; the job's log holds its output", path, exit)
	}

	if buf.over {
		return nil, mgmtenv.Refuse(code, "the answer of CF to %s is larger than the step reads", path)
	}

	var body struct {
		Resources *[]cfResource `json:"resources"`
		Errors    []struct {
			Detail string `json:"detail"`
		} `json:"errors"`
	}

	err = json.Unmarshal(buf.Bytes(), &body)

	switch {
	case err != nil:
		return nil, mgmtenv.Refuse(code, "CF answered %s with something other than JSON", path)
	case len(body.Errors) > 0:
		return nil, mgmtenv.Refuse(code, "CF answered %s with the error %s", path, quote(body.Errors[0].Detail))
	case body.Resources == nil:
		return nil, mgmtenv.Refuse(code, "CF answered %s with no list of resources", path)
	}

	return *body.Resources, nil
}

// stratosSpace is the GUID of the space the Stratos addon deploys into, or
// "" when there is none.
func (x *teardownRun) stratosSpace(ctx context.Context, step, code string) (string, error) {
	orgs, err := x.cfList(ctx, step, code, "/v3/organizations?names="+url.QueryEscape(tdStratosOrg))
	if err != nil || len(orgs) == 0 {
		return "", err
	}

	spaces, err := x.cfList(ctx, step, code, "/v3/spaces?names="+url.QueryEscape(tdStratosSpace)+"&organization_guids="+url.QueryEscape(orgs[0].GUID))
	if err != nil || len(spaces) == 0 {
		return "", err
	}

	return spaces[0].GUID, nil
}

// cfLeft is a skip message when CF is gone, so nothing Stratos made in it
// is left.
func (x *teardownRun) cfLeft() (string, bool) {
	if x.listed(x.cfSubject()) {
		return "", true
	}

	return "skipped, since no director lists " + x.cfSubject().dep + ", so nothing Stratos made in CF is left", false
}

// deleteStratosApps deletes each app in the Stratos space, and refuses
// unless CF then lists none there.
func (x *teardownRun) deleteStratosApps(ctx context.Context) (string, int, error) {
	if msg, ok := x.cfLeft(); !ok {
		return msg, 0, nil
	}

	if x.dry {
		return fmt.Sprintf("dry run: would delete every app in space %s of org %s with cf delete -f -r, and changed nothing", tdStratosSpace, tdStratosOrg), 0, nil
	}

	err := x.cfReady(ctx)
	if err != nil {
		return "", 0, err
	}

	space, err := x.stratosSpace(ctx, tdStepDeleteApp, codeTeardownAppDeleteFailed)
	if err != nil {
		return "", 0, err
	}

	if space == "" {
		return fmt.Sprintf("skipped, since CF has no space %s in org %s", tdStratosSpace, tdStratosOrg), 0, nil
	}

	apps, err := x.cfList(ctx, tdStepDeleteApp, codeTeardownAppDeleteFailed, "/v3/apps?space_guids="+url.QueryEscape(space))
	if err != nil {
		return "", 0, err
	}

	if len(apps) == 0 {
		return fmt.Sprintf("skipped, since space %s of org %s holds no app", tdStratosSpace, tdStratosOrg), 0, nil
	}

	err = x.cfTarget(ctx, tdStepDeleteApp, codeTeardownAppDeleteFailed)
	if err != nil {
		return "", 0, err
	}

	var deleted []string

	for _, a := range apps {
		_, err = x.cfr.cfCmd(ctx, tdStepDeleteApp, nil, "delete", a.Name, "-f", "-r")
		if err != nil {
			return "", 0, err
		}

		deleted = append(deleted, a.Name)
	}

	left, err := x.cfList(ctx, tdStepDeleteApp, codeTeardownAppDeleteFailed, "/v3/apps?space_guids="+url.QueryEscape(space))
	if err != nil {
		return "", 0, err
	}

	if len(left) > 0 {
		return "", 0, mgmtenv.Refuse(codeTeardownAppDeleteFailed, "space %s still holds the apps %s after cf delete; the job's log holds its output", tdStratosSpace, names(resourceNames(left)))
	}

	return fmt.Sprintf("deleted the apps %s and their routes from space %s of org %s", names(deleted), tdStratosSpace, tdStratosOrg), 0, nil
}

// cfTarget targets the Stratos space.
func (x *teardownRun) cfTarget(ctx context.Context, step, code string) error {
	exit, err := x.cfr.cfCmd(ctx, step, nil, "target", "-o", tdStratosOrg, "-s", tdStratosSpace)
	if err != nil {
		return err
	}

	if exit != 0 {
		return mgmtenv.Refuse(code, "cf target -o %s -s %s exited %d; the job's log holds its output", tdStratosOrg, tdStratosSpace, exit)
	}

	return nil
}

// deleteStratosServices records the GUID of each managed service instance
// in the Stratos space, deletes each service key of those instances, then
// every service instance there, waiting for each, and refuses unless CF
// then lists none there. Once the instances are gone it deletes the
// security groups that let Stratos reach its database, the CF API, and
// app SSH. A key or group CF no longer lists is already gone.
func (x *teardownRun) deleteStratosServices(ctx context.Context) (string, int, error) {
	if msg, ok := x.cfLeft(); !ok {
		return msg, 0, nil
	}

	if x.dry {
		return fmt.Sprintf("dry run: would delete each service key of every service instance in space %s of org %s with cf delete-service-key -f, "+
			"every service instance there with cf delete-service -f --wait, and then the security groups with %s, and changed nothing",
			tdStratosSpace, tdStratosOrg, groupDeletes(stratosGroups)), 0, nil
	}

	err := x.cfReady(ctx)
	if err != nil {
		return "", 0, err
	}

	space, err := x.stratosSpace(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed)
	if err != nil {
		return "", 0, err
	}

	var msg string

	switch space {
	case "":
		msg = fmt.Sprintf("found no space %s in org %s", tdStratosSpace, tdStratosOrg)
	default:
		msg, err = x.deleteStratosInstances(ctx, space)
		if err != nil {
			return "", 0, err
		}
	}

	groups := make([]string, 0, len(stratosGroups))

	for _, name := range stratosGroups {
		group, err := x.deleteStratosGroup(ctx, name)
		if err != nil {
			return "", 0, err
		}

		groups = append(groups, group)
	}

	return msg + ", and " + strings.Join(groups, ", "), 0, nil
}

// deleteStratosInstances deletes the service keys and then the service
// instances in space, and says what it deleted.
func (x *teardownRun) deleteStratosInstances(ctx context.Context, space string) (string, error) {
	list := "/v3/service_instances?space_guids=" + url.QueryEscape(space)

	svcs, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil {
		return "", err
	}

	if len(svcs) == 0 {
		return fmt.Sprintf("found no service instance in space %s of org %s", tdStratosSpace, tdStratosOrg), nil
	}

	var managed []cfResource

	for _, s := range svcs {
		if s.Type == "managed" && s.GUID != "" {
			managed = append(managed, s)
		}
	}

	// The record comes first, so a run that stops partway still knows
	// which deployments are going away.
	err = addRecordNames(filepath.Join(x.dir, tdStratosRecordName), resourceGUIDs(managed))
	if err != nil {
		return "", stepFailed(err)
	}

	err = x.cfTarget(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed)
	if err != nil {
		return "", err
	}

	var keys []string

	for _, s := range managed {
		deleted, err := x.deleteServiceKeys(ctx, s)
		if err != nil {
			return "", err
		}

		keys = append(keys, deleted...)
	}

	for _, s := range svcs {
		_, err = x.cfr.cfCmd(ctx, tdStepDeleteDatabase, nil, "delete-service", s.Name, "-f", "--wait")
		if err != nil {
			return "", err
		}
	}

	left, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil {
		return "", err
	}

	if len(left) > 0 {
		return "", mgmtenv.Refuse(codeTeardownServiceDeleteFailed, "space %s still holds the service instances %s after cf delete-service; the job's log holds its output",
			tdStratosSpace, names(resourceNames(left)))
	}

	msg := fmt.Sprintf("deleted the service instances %s from space %s, %d of them managed by a broker", names(resourceNames(svcs)), tdStratosSpace, len(managed))
	if len(keys) > 0 {
		msg = fmt.Sprintf("deleted the service keys %s, then %s", names(keys), strings.TrimPrefix(msg, "deleted "))
	}

	return msg, nil
}

// deleteServiceKeys deletes each service key of the instance s and
// refuses unless CF then lists none. It returns the keys it deleted.
func (x *teardownRun) deleteServiceKeys(ctx context.Context, s cfResource) ([]string, error) {
	list := "/v3/service_credential_bindings?type=key&service_instance_guids=" + url.QueryEscape(s.GUID)

	keys, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil || len(keys) == 0 {
		return nil, err
	}

	for _, k := range keys {
		_, err = x.cfr.cfCmd(ctx, tdStepDeleteDatabase, nil, "delete-service-key", s.Name, k.Name, "-f")
		if err != nil {
			return nil, err
		}
	}

	left, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil {
		return nil, err
	}

	if len(left) > 0 {
		return nil, mgmtenv.Refuse(codeTeardownServiceDeleteFailed, "the service instance %s still has the service keys %s after cf delete-service-key; the job's log holds its output",
			s.Name, names(resourceNames(left)))
	}

	return resourceNames(keys), nil
}

// stratosGroups are the security groups bound to the console's space: the
// two the Stratos verb binds for the database and for CF through HAProxy,
// and the two the addon adds for the CF API and app SSH.
var stratosGroups = []string{stratosDBGroup, "stratos-api", "stratos-app-ssh", stratosCFGroup}

// groupDeletes names the cf command that deletes each of groups.
func groupDeletes(groups []string) string {
	cmds := make([]string, 0, len(groups))
	for _, g := range groups {
		cmds = append(cmds, "cf delete-security-group "+g+" -f")
	}

	return strings.Join(cmds, ", ")
}

// deleteStratosGroup deletes the console's security group name, and
// refuses unless CF then lists no such group.
func (x *teardownRun) deleteStratosGroup(ctx context.Context, name string) (string, error) {
	list := "/v3/security_groups?names=" + url.QueryEscape(name)

	groups, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil {
		return "", err
	}

	if len(groups) == 0 {
		return "found no security group " + name, nil
	}

	_, err = x.cfr.cfCmd(ctx, tdStepDeleteDatabase, nil, "delete-security-group", name, "-f")
	if err != nil {
		return "", err
	}

	left, err := x.cfList(ctx, tdStepDeleteDatabase, codeTeardownServiceDeleteFailed, list)
	if err != nil {
		return "", err
	}

	if len(left) > 0 {
		return "", mgmtenv.Refuse(codeTeardownServiceDeleteFailed, "CF still lists the security group %s after cf delete-security-group; the job's log holds its output", name)
	}

	return "deleted the security group " + name, nil
}

// resourceGUIDs are the GUIDs of rs.
func resourceGUIDs(rs []cfResource) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.GUID)
	}

	return out
}

// resourceNames are the names of rs.
func resourceNames(rs []cfResource) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Name)
	}

	return out
}

// verifyStratos waits until the OCF director lists no deployment for a
// database instance the verb deleted, and then removes the Stratos gate
// marker.
func (x *teardownRun) verifyStratos(ctx context.Context) (string, int, error) {
	if x.dry {
		return x.finish("", nil, nil)
	}

	var left []string

	err := x.poll(ctx, func() error {
		err := x.gather(ctx, tdStepVerify, codeTeardownVerifyFailed, false)
		if err != nil {
			return err
		}

		left, err = x.stratosDeps()
		if err != nil {
			return err
		}

		if len(left) > 0 {
			return errTDStillListed
		}

		return nil
	})

	switch {
	case errors.Is(err, errTDStillListed):
		return "", 0, mgmtenv.Refuse(codeTeardownVerifyFailed, "the OCF director still lists Stratos's database deployment %s; Blacksmith may still be deleting it, so retry", names(left))
	case err != nil:
		return "", 0, err
	}

	return x.finish("no director lists a deployment for Stratos's database", []string{x.stratosMarker()}, nil)
}

// errTDStillListed is a poll's check that found something still listed.
var errTDStillListed = errors.New("still listed")

// poll runs check until it passes, refuses, or has run the verb's tries,
// waiting the verb's pause between runs. A cancel stops it.
func (x *teardownRun) poll(ctx context.Context, check func() error) error {
	var err error

	for try := range max(x.t.tries, 1) {
		if try > 0 {
			select {
			case <-time.After(x.t.pause):
			case <-x.j.Done():
			case <-ctx.Done():
				return fmt.Errorf("wait to check again: %w", ctx.Err())
			}
		}

		cp := x.j.Checkpoint()
		if cp != nil {
			return cp
		}

		err = check()

		var refusal *mgmtenv.Refusal

		if err == nil || errors.As(err, &refusal) || errors.Is(err, ErrCanceled) {
			return err
		}
	}

	return err
}

// readRecordNames reads a record of names, which a missing record holds
// none of.
func readRecordNames(path string) ([]string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a record under ocfp's own state home
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}

	var out []string

	err = json.Unmarshal(data, &out)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}

	return out, nil
}

// addRecordNames adds names to the record at path, keeping those it holds.
func addRecordNames(path string, add []string) error {
	have, err := readRecordNames(path)
	if err != nil {
		return err
	}

	for _, n := range add {
		if !slices.Contains(have, n) {
			have = append(have, n)
		}
	}

	if have == nil {
		have = []string{}
	}

	data, err := json.Marshal(have)
	if err != nil {
		return fmt.Errorf("encode %s: %w", filepath.Base(path), err)
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("make %s: %w", filepath.Dir(path), err)
	}

	return writeWhole(path, append(data, '\n'))
}
