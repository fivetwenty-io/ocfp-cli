package jobexec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbBlocConfigSet edits one section of the bloc's definition in the
// bastion's config file. The request's env names the section, the revision
// of it that the requester read, and the fields that change. The new values
// are the verb's input line, a JSON object of those fields, so they never
// sit in the request, its env, or argv. A value is a string or a list of
// strings, as the definition shows it, and an empty one clears the field.
//
// The verb changes the config file and nothing else. It holds a lock,
// compares the revision, edits a copy, loads the copy as ocfp would, and
// renames it into place only when it loads. A backup stays beside the file.
const verbBlocConfigSet = "bloc-config.set"

// verbBlocConfigSetAccess edits one of the two fields that say which
// addresses reach the bloc or leave it: allowed_ingress_ips and
// egress_ranges. verbBlocConfigSet refuses both. The request's env holds the
// ranges before and after, so its record says exactly what changed, and the
// verb refuses when before is not what the file holds.
const verbBlocConfigSetAccess = "bloc-config.set-access"

// The request variables of the two verbs. envBlocConfigFields holds the
// field names, joined by commas. envBlocConfigBefore and envBlocConfigAfter
// hold ranges joined by commas, or noRanges.
const (
	envBlocConfigSection  = "OCFP_BLOC_CONFIG_SECTION"
	envBlocConfigRevision = "OCFP_BLOC_CONFIG_REVISION"
	envBlocConfigFields   = "OCFP_BLOC_CONFIG_FIELDS"
	envBlocConfigBefore   = "OCFP_BLOC_CONFIG_BEFORE"
	envBlocConfigAfter    = "OCFP_BLOC_CONFIG_AFTER"
)

// noRanges is the word for an empty list of ranges.
const noRanges = "none"

// blocConfigBudget is how long the verbs have to stop once a cancel arrives.
const blocConfigBudget = 30 * time.Second

// blocConfigStepWrite is the step that edits the file.
const blocConfigStepWrite = "write"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{
	name:         verbBlocConfigSet,
	cancelBudget: blocConfigBudget,
	run:          runBlocConfigSet,
	input:        verbInput{max: maxVerbInput, code: blocenv.CodeBlocConfigInvalid},
})

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbBlocConfigSetAccess, cancelBudget: blocConfigBudget, run: runBlocConfigSetAccess})

// blocConfigEnvNames is the request variables the two verbs read.
func blocConfigEnvNames() []string {
	return []string{envBlocConfigSection, envBlocConfigRevision, envBlocConfigFields, envBlocConfigBefore, envBlocConfigAfter}
}

// patchValue is one value of a patch: a string, or a list of strings.
type patchValue struct {
	one    string
	list   []string
	isList bool
}

// UnmarshalJSON reads a string or a list of strings, and nothing else.
func (v *patchValue) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)

	switch {
	case len(b) > 0 && b[0] == '[':
		v.isList = true

		return json.Unmarshal(b, &v.list) //nolint:wrapcheck // the caller drops the message, which may quote the value
	case len(b) > 0 && b[0] == '"':
		return json.Unmarshal(b, &v.one) //nolint:wrapcheck // the caller drops the message, which may quote the value
	}

	return errNotOne
}

// blocConfigEdit is the verbs, with what they read from their host made
// explicit.
type blocConfigEdit struct {
	// stateHome is ocfp's state home on the bastion.
	stateHome string

	// bloc reads the bloc this host serves from its enrollment.
	bloc func() (string, error)

	// source is the config file that holds the bloc.
	source func(bloc string) (string, error)

	// deployments is the directory of the deployment repositories.
	deployments string

	// env reads a request variable.
	env func(name string) string
}

// blocConfigRun is one run of a verb.
type blocConfigRun struct {
	*blocRun

	s blocConfigEdit

	bloc, file        string
	section, revision string
	names             []string

	// edits changes the file, and shows says whether the edited section
	// holds what the request asked for.
	edits []config.BlocEdit
	shows func(BlocSection) bool

	// before and after are the ranges of an access edit, whose record
	// carries them.
	access        bool
	before, after []string

	// now is the value of the field of set-access as a section shows it.
	now func(BlocSection) []string

	// check is what the edit must also pass against the file as it stands.
	check func(held []byte, was BlocDefinition) error

	// notChecked names the blocs whose VMID ranges the edit overlaps and
	// is not refused for.
	notChecked []string
}

func runBlocConfigSet(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostBlocConfigEdit().set(ctx, j)
}

func runBlocConfigSetAccess(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostBlocConfigEdit().setAccess(ctx, j)
}

// set runs bloc-config.set.
func (s blocConfigEdit) set(ctx context.Context, j Job) (int, error) {
	x := s.start(verbBlocConfigSet, j)

	return x.runAll(ctx, func() error { return x.readPatch(jobInput(j)) })
}

// setAccess runs bloc-config.set-access.
func (s blocConfigEdit) setAccess(ctx context.Context, j Job) (int, error) {
	x := s.start(verbBlocConfigSetAccess, j)

	return x.runAll(ctx, x.readAccess)
}

func (s blocConfigEdit) start(name string, j Job) *blocConfigRun {
	return &blocConfigRun{ //nolint:exhaustruct // the steps fill the rest
		blocRun: newBlocRun(blocDeploy{}, blocKind{verb: name, state: blocConfigState}, j), s: s,
	}
}

// runAll runs the steps: render, which checks the request with read, and
// write.
func (x *blocConfigRun) runAll(ctx context.Context, read func() error) (int, error) {
	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(blocenv.CodeBlocConfigInvalid, func(context.Context) (string, int, error) { return x.render(read) })},
		{blocConfigStepWrite, codedStep(blocenv.CodeBlocConfigWriteFailed, x.write)},
	})
}

// render checks the request and finds the config file. It writes nothing.
func (x *blocConfigRun) render(read func() error) (string, int, error) {
	x.section, x.revision = x.s.env(envBlocConfigSection), x.s.env(envBlocConfigRevision)
	x.names = strings.Split(x.s.env(envBlocConfigFields), ",")

	err := read()
	if err != nil {
		return "", 0, err
	}

	x.bloc, err = x.s.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeBlocConfigUnreadable, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	x.file, err = x.s.source(x.bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeBlocConfigUnreadable, "ocfp cannot load the config of %s as it stands, so it cannot check an edit", x.bloc)
	}

	return "the edit changes " + strings.Join(x.names, ", ") + " in the " + x.section + " section of " + x.bloc, 0, nil
}

// readPatch reads the patch of bloc-config.set from the input line. No
// refusal quotes a value.
func (x *blocConfigRun) readPatch(input []byte) error {
	fields, ok := editSections[x.section]
	if !ok {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "the section %s cannot be edited; the sections that can are %s", quote(x.section), strings.Join(slices.Sorted(maps.Keys(editSections)), ", "))
	}

	var patch map[string]patchValue

	if json.Unmarshal(input, &patch) != nil || len(patch) == 0 {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "the input line is not a JSON object whose values are strings and lists of strings")
	}

	names := slices.Sorted(maps.Keys(patch))

	for _, name := range names {
		if a, ok := accessFields[name]; ok && a.section == x.section {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "%s says which addresses are let through, and only %s changes it", name, verbBlocConfigSetAccess)
		}

		if _, ok := fields[name]; !ok {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "the field %s of the %s section cannot be edited", quote(name), x.section)
		}
	}

	if !slices.Equal(names, slices.Sorted(slices.Values(x.names))) {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s does not name the fields that the input line changes", envBlocConfigFields)
	}

	for _, name := range names {
		edits, err := fields[name].edits(patch[name])
		if err != nil {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s %s", name, err.Error())
		}

		x.edits = append(x.edits, edits...)
	}

	x.names = names
	x.check = func(_ []byte, was BlocDefinition) error {
		switch x.section {
		case sectionBastion:
			return onProxmox(x.bloc, was)
		case sectionDeployments:
			return x.checkModes(was)
		default:
			return nil
		}
	}
	x.shows = func(s BlocSection) bool {
		for name, v := range patch {
			i := slices.IndexFunc(s.Fields, func(f BlocField) bool { return f.Key == name })
			if i >= 0 && !fields[name].shows(s.Fields[i], v) {
				return false
			}
		}

		return true
	}

	return nil
}

// readAccess reads the request of bloc-config.set-access from its env.
func (x *blocConfigRun) readAccess() error {
	name := x.s.env(envBlocConfigFields)

	if x.section == sectionProvider {
		return x.readPlacement(name)
	}

	f, ok := accessFields[name]
	if !ok || f.section != x.section {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "%s edits allowed_ingress_ips in the ingress section and egress_ranges in the network section, and nothing else", verbBlocConfigSetAccess)
	}

	err := x.readBeforeAfter()
	if err != nil {
		return err
	}

	x.now = func(s BlocSection) []string { return listOf(s, name) }

	err = checkEntries(x.after)
	if err == nil {
		err = f.check(x.after)
	}

	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s %s", name, err.Error())
	}

	x.edits = []config.BlocEdit{{Path: f.path, Value: x.after, Remove: false}}
	x.shows = func(s BlocSection) bool { return slices.Equal(x.now(s), x.after) }

	return nil
}

// readBeforeAfter reads the values before and after the change from the env
// of bloc-config.set-access.
func (x *blocConfigRun) readBeforeAfter() error {
	x.access = true
	x.before, x.after = ranges(x.s.env(envBlocConfigBefore)), ranges(x.s.env(envBlocConfigAfter))

	if x.s.env(envBlocConfigAfter) == "" || x.s.env(envBlocConfigBefore) == "" {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "the request names no values before or after; the word for none is %s", noRanges)
	}

	return nil
}

// ranges is the ranges that a request variable holds.
func ranges(v string) []string {
	if v == "" || v == noRanges {
		return []string{}
	}

	return strings.Split(v, ",")
}

// listOf is the list that the field key of s holds, and an empty one when s
// leaves the field out.
func listOf(s BlocSection, key string) []string {
	for _, f := range s.Fields {
		if f.Key == key {
			return f.List
		}
	}

	return []string{}
}

// sectionOf is the section id of d.
func sectionOf(d BlocDefinition, id string) (BlocSection, bool) {
	for _, s := range d.Sections {
		if s.ID == id {
			return s, true
		}
	}

	return BlocSection{}, false
}

// blocConfigResult is what a verb writes on stdout once the file is
// changed. It names the fields and never their values, except the ranges of
// an access edit.
type blocConfigResult struct {
	Section  string    `json:"section"`
	Fields   []string  `json:"fields"`
	Before   string    `json:"revision_before"`
	After    string    `json:"revision_after"`
	WasRange *[]string `json:"ranges_before,omitempty"`
	IsRange  *[]string `json:"ranges_after,omitempty"`
	// NotChecked names the blocs on another api_endpoint whose VMID ranges
	// overlap the new one.
	NotChecked []string `json:"ranges_not_checked,omitempty"`
}

// write edits the file under the lock, when the section is still the one
// the requester read.
func (x *blocConfigRun) write(ctx context.Context) (string, int, error) {
	release, err := lockConfigFile(ctx, x.s.stateHome)
	if err != nil {
		return "", 0, err
	}
	defer release()

	held, err := os.ReadFile(x.file)
	if err != nil {
		return "", 0, mgmtenv.Refuse(blocenv.CodeBlocConfigWriteFailed, "the config file of %s cannot be read", x.bloc)
	}

	was, err := ReadBlocDefinition(x.file, x.bloc)
	if err != nil || len(was.Sections) == 0 {
		return "", 0, mgmtenv.Refuse(blocenv.CodeBlocConfigUnreadable, "ocfp cannot load the config of %s as it stands, so it cannot check an edit", x.bloc)
	}

	before, _ := sectionOf(was, x.section)
	if before.Revision != x.revision || (x.access && !slices.Equal(x.now(before), x.before)) {
		return "", 0, x.changed()
	}

	if x.check != nil {
		err = x.check(held, was)
		if err != nil {
			return "", 0, err
		}
	}

	data, err := config.EditBloc(held, x.bloc, "the config file", x.placed(held))
	if err != nil {
		return "", 0, x.unspliced(err)
	}

	after, err := x.replace(was, held, data)
	if err != nil {
		return "", 0, err
	}

	err = x.report(before, after)
	if err != nil {
		return "", 0, err
	}

	return "changed " + strings.Join(x.names, ", ") + " in the config file, and nothing that runs", 0, nil
}

// replace puts data in the config file's place, when ocfp accepts it and
// the file still holds held. It returns the section as it now stands.
func (x *blocConfigRun) replace(was BlocDefinition, held, data []byte) (BlocSection, error) {
	var after BlocSection

	_, err := config.ReplaceConfigFile(x.file, held, data, func(tmp string) error {
		var err error

		after, err = x.accepted(was, tmp)

		return err
	})

	var refusal *mgmtenv.Refusal

	switch {
	case errors.As(err, &refusal):
		return BlocSection{}, refusal
	case errors.Is(err, config.ErrConfigFileChanged):
		return BlocSection{}, x.changed()
	case errors.Is(err, config.ErrConfigFileForeign):
		return BlocSection{}, mgmtenv.Refuse(blocenv.CodeBlocConfigWriteFailed, "the config file of %s belongs to another user than the one ocfp runs as, so nothing was written; give it back to that user on the bastion", x.bloc)
	case err != nil:
		return BlocSection{}, stepFailed(err)
	}

	return after, nil
}

// report writes the result on the job's stdout, and names the blocs whose
// overlapping ranges were not refused.
func (x *blocConfigRun) report(before, after BlocSection) error {
	out := blocConfigResult{Section: x.section, Fields: x.names, Before: before.Revision, After: after.Revision, WasRange: nil, IsRange: nil, NotChecked: x.notChecked}
	if x.access {
		out.WasRange, out.IsRange = &x.before, &x.after
	}

	b, err := json.Marshal(out)
	if err != nil {
		return stepFailed(fmt.Errorf("encode the result: %w", err))
	}

	err = x.j.Log("stdout", string(b))
	if err != nil {
		return stepFailed(err)
	}

	if len(x.notChecked) > 0 {
		names := make([]string, 0, len(x.notChecked))
		for _, name := range x.notChecked {
			names = append(names, quote(name))
		}

		err = x.j.Log("stdout", "the new range also overlaps the range of "+strings.Join(names, ", ")+
			", on another api_endpoint; it was not refused, so pick another range if both reach the same Proxmox cluster")
		if err != nil {
			return stepFailed(err)
		}
	}

	return nil
}

// unspliced is the refusal of an edit that EditBloc could not make.
func (x *blocConfigRun) unspliced(err error) error {
	why := "it is laid out in a way this edit cannot change alone"

	var r *config.BlocEditRefusalError
	if errors.As(err, &r) {
		why = r.Reason
	}

	return mgmtenv.Refuse(blocenv.CodeBlocConfigWriteFailed, "the config file of %s was not changed, because %s; edit it on the bastion", x.bloc, why)
}

func (x *blocConfigRun) changed() error {
	return mgmtenv.Refuse(blocenv.CodeBlocConfigChanged, "the %s section of %s changed after it was read, so nothing was written; read it again", x.section, x.bloc)
}

// placed is the run's edits, with the DNS servers under the name that the
// file already gives them, because dnsServers and dns_servers win over dns,
// and with a deployment's mode inside its block when the file writes one.
func (x *blocConfigRun) placed(data []byte) []config.BlocEdit {
	out := slices.Clone(x.edits)

	for i, e := range out {
		if len(e.Path) == 2 && e.Path[0] == sectionDeployments && config.BlocHoldsBlock(data, x.bloc, e.Path) {
			out[i].Path = append(slices.Clone(e.Path), "mode")
		}

		if !slices.Equal(e.Path, []string{"network", "dns"}) {
			continue
		}

		for _, name := range []string{"dnsServers", "dns_servers"} {
			if p := []string{"network", name}; config.BlocHoldsKey(data, x.bloc, p) {
				out[i].Path = p

				break
			}
		}
	}

	return out
}

// accepted loads the edited copy at tmp as ocfp would, and refuses it when
// ocfp does not load it, when it has a problem that was did not, or when it
// does not hold what the request asked for. It returns the edited section.
func (x *blocConfigRun) accepted(was BlocDefinition, tmp string) (BlocSection, error) {
	now, err := ReadBlocDefinition(tmp, x.bloc)
	if err != nil {
		return BlocSection{}, mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "ocfp cannot find %s in the edited config", x.bloc)
	}

	for _, p := range now.Problems {
		if !slices.Contains(was.Problems, p) {
			return BlocSection{}, mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "ocfp refuses the edited config: %s", quote(p.Message))
		}
	}

	after, ok := sectionOf(now, x.section)
	if !ok || !x.shows(after) {
		return BlocSection{}, mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "another setting in the config file overrides this one, so the edit would not take effect")
	}

	return after, nil
}

// hostBlocConfigEdit is the verbs as they run on the bastion.
func hostBlocConfigEdit() blocConfigEdit {
	return blocConfigEdit{
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		source: func(bloc string) (string, error) {
			cfg, err := config.LoadWithParams("", bloc)
			if err != nil {
				return "", err //nolint:wrapcheck // the caller drops the message, which may quote the file
			}

			if cfg.SourcePath == "" {
				return "", config.ErrNoSourcePath
			}

			return cfg.SourcePath, nil
		},
		deployments: hostDeploymentsDir(),
		env:         os.Getenv,
	}
}
