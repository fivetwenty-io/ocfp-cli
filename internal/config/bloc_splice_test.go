package config_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// untidy is a file that a re-render would tidy, so it shows whether an edit
// keeps the bytes it does not own.
const untidy = `---
# head comment


pve:   {username: "root@pam"}   # flow with spaces
blocs:
    # about lab
    lab:
        provider:   'pve'      # aligned
        "nodes":
        # the first
        - pve1   # first
        # the second
        - "pve2"

        pin_az_nodes: yes
        vm_storage:  local-lvm   # fast
        iso_storage: 'local'
        note: |
          keep
            indented

        empty:
        tilde: ~
        big: 0x1F
        ranges: [ 10.0.0.0/8,  "192.168.0.0/16" ]  # flow
        label: "café"
        bastion: { flavor: m1.small }
        deployments:
          # about bosh
          bosh: dev
        network:
    other: &o
        provider: aws


x-anchored: *o
# tail comment
`

func TestEditBlocKeepsEveryOtherByte(t *testing.T) {
	t.Parallel()

	one := func(path string, v any) config.BlocEdit {
		return config.BlocEdit{Path: strings.Split(path, "."), Value: v}
	}

	for name, c := range map[string]struct {
		edit     config.BlocEdit
		old, new string
	}{
		"plain":      {one("vm_storage", "ceph"), "local-lvm   # fast", "ceph   # fast"},
		"single":     {one("iso_storage", "it's"), "'local'", "'it''s'"},
		"needsquote": {one("vm_storage", "123"), "local-lvm", `"123"`},
		"bool":       {one("pin_az_nodes", false), "pin_az_nodes: yes", "pin_az_nodes: false"},
		"null":       {one("tilde", "set"), "tilde: ~", "tilde: set"},
		"emptyvalue": {one("empty", 3), "empty:\n", "empty: 3\n"},
		"nested":     {one("deployments.bosh", "release"), "bosh: dev", "bosh: release"},
		"flowlist":   {one("ranges", []string{"10.0.0.0/8"}), `[ 10.0.0.0/8,  "192.168.0.0/16" ]  # flow`, "[10.0.0.0/8]  # flow"},
		"nonascii":   {one("label", "thé"), `"café"`, `"thé"`},
		"listadd": {
			one("nodes", []string{"pve1", "pve2", "pve3"}),
			"        - \"pve2\"\n", "        - \"pve2\"\n        - pve3\n",
		},
		"listdrop": {one("nodes", []string{"pve1"}), "        # the second\n        - \"pve2\"\n", ""},
		"listswap": {one("nodes", []string{"pve1", "pve9"}), "        # the second\n        - \"pve2\"\n", "        - pve9\n"},
		"listempty": {
			one("nodes", []string{}),
			"\"nodes\":\n        # the first\n        - pve1   # first\n        # the second\n        - \"pve2\"\n",
			"\"nodes\": []\n        # the first\n",
		},
		"added": {
			one("disk_storage", "local"),
			"    lab:\n", "    lab:\n        disk_storage: local\n",
		},
		"addedUnderEmpty": {
			one("network.dns", []string{"10.0.0.1"}),
			"        network:\n", "        network:\n            dns: [10.0.0.1]\n",
		},
		"addedUnderBlock": {
			one("deployments.cf", "dev"),
			"        deployments:\n", "        deployments:\n          cf: dev\n",
		},
		"removed": {
			config.BlocEdit{Path: []string{"big"}, Remove: true},
			"        big: 0x1F\n", "",
		},
	} {
		if !strings.Contains(untidy, c.old) {
			t.Fatalf("%s: the fixture lacks %q", name, c.old)
		}

		for eolName, eol := range map[string]string{"lf": "\n", "crlf": "\r\n"} {
			crlf := func(s string) string { return strings.ReplaceAll(s, "\n", eol) }

			got, err := config.EditBloc([]byte(crlf(untidy)), "lab", "config.yml", []config.BlocEdit{c.edit})
			if err != nil {
				t.Errorf("%s %s: %v", name, eolName, err)

				continue
			}

			if want := crlf(strings.Replace(untidy, c.old, c.new, 1)); string(got) != want {
				t.Errorf("%s %s:\n got %q\nwant %q", name, eolName, got, want)
			}
		}
	}
}

func TestEditBlocKeepsAMissingFinalNewline(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		in, want string
		value    any
	}{
		"scalar": {"name: lab\nvm_storage: a", "name: lab\nvm_storage: b", "b"},
		"list":   {"name: lab\nvm_storage:\n- a\n- b", "name: lab\nvm_storage:\n- b\n- a", []string{"b", "a"}},
		"added":  {"name: lab", "name: lab\nvm_storage: b", "b"},
	} {
		got, err := config.EditBloc([]byte(c.in), "lab", "config.yml", []config.BlocEdit{{Path: []string{"vm_storage"}, Value: c.value}})
		if err != nil || string(got) != c.want {
			t.Errorf("%s: got %q, %v, want %q", name, got, err, c.want)
		}
	}
}

// What cannot be spliced is refused with its reason, and nothing is
// rendered.
func TestEditBlocRefusesWhatItCannotSplice(t *testing.T) {
	t.Parallel()

	const head = "blocs:\n  lab:\n    provider: pve\n"

	for name, c := range map[string]struct {
		body, path, reason string
		value              any
	}{
		"alias":        {"n: &n 1\n" + head + "    a: *n\n", "a", "alias", "x"},
		"anchor":       {head + "    a: &n 1\n", "a", "anchor", "x"},
		"anchoredBloc": {"blocs:\n  lab: &l\n    a: 1\n  other: *l\n", "a", "anchor", "x"},
		"tag":          {head + "    a: !!str 1\n", "a", "tag", "x"},
		"merge":        {"d: &d\n  b: 1\n" + head + "    <<: *d\n", "a", "alias", "x"},
		"flowMap":      {head + "    a: {b: 1}\n", "a.b", "flow map", "x"},
		"flowBloc":     {"blocs:\n  lab: {a: 1}\n", "a", "flow map", "x"},
		"duplicate":    {head + "    a: 1\n    a: 2\n", "a", "twice", "x"},
		"unparsable":   {head + "    a: [\n", "a", "does not parse", "x"},
		"nullParent":   {head + "    a: ~\n", "a.b", "not a block", "x"},
		"scalarParent": {head + "    a: none\n", "a.b", "not a block", "x"},
		"multiPlain":   {head + "    a: one\n      two\n", "a", "more than one line", "x"},
		"multiQuoted":  {head + "    a: \"one\n      two\"\n", "a", "more than one line", "x"},
		"blockScalar":  {head + "    a: |\n      one\n", "a", "more than one line", "x"},
		"multiFlow":    {head + "    a: [one,\n      two]\n", "a", "more than one line", []string{"x"}},
		"mapItem":      {head + "    a:\n    - b: 1\n      c: 2\n", "a", "list", []string{"x"}},
		"aliasItem":    {"n: &n 1\n" + head + "    a:\n    - *n\n", "a", "alias", []string{"x"}},
		"holdsBlock":   {head + "    a:\n      b: 1\n", "a", "block", "x"},
		"newline":      {head + "    a: 1\n", "a", "line break", "x\ny"},
	} {
		out, err := config.EditBloc([]byte(c.body), "lab", "config.yml", []config.BlocEdit{{Path: strings.Split(c.path, "."), Value: c.value}})
		if !errors.Is(err, config.ErrBlocEditUnsafe) || out != nil {
			t.Errorf("%s: %q, err = %v, want ErrBlocEditUnsafe", name, out, err)

			continue
		}

		if !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: err = %v, want it to name %q", name, err, c.reason)
		}
	}
}

// A block that the file does not hold is added as the first lines of the
// block above it, at that block's own indent, and nothing else changes.
func TestEditBlocAddsAMissingBlock(t *testing.T) {
	t.Parallel()

	const (
		lab   = "blocs:\n    lab:\n        provider: pve # note\n"
		added = "blocs:\n    lab:\n"
		rest  = "        provider: pve # note\n"
	)

	for name, c := range map[string]struct{ in, path, want string }{
		"tailscale": {lab, "tailscale.enabled", added + "        tailscale:\n            enabled: x\n" + rest},
		"ingress":   {lab, "ingress.provider", added + "        ingress:\n            provider: x\n" + rest},
		"artifacts": {lab, "artifacts.cpu", added + "        artifacts:\n            cpu: x\n" + rest},
		"data": {
			lab + "        artifacts:\n           cpu: 2\n", "artifacts.data.storage_pool",
			lab + "        artifacts:\n           data:\n              storage_pool: x\n           cpu: 2\n",
		},
		"tls": {
			lab + "        artifacts:\n", "artifacts.tls.mode",
			lab + "        artifacts:\n            tls:\n                mode: x\n",
		},
		"both":       {lab, "artifacts.data.storage_pool", added + "        artifacts:\n            data:\n                storage_pool: x\n" + rest},
		"emptyLeaf":  {lab + "        tailscale:\n", "tailscale.enabled", lab + "        tailscale:\n            enabled: x\n"},
		"emptyNoEOL": {lab + "        tailscale:", "tailscale.enabled", lab + "        tailscale:\n            enabled: x"},
		"noEOL":      {"blocs:\n  lab:\n    a: 1", "ingress.provider", "blocs:\n  lab:\n    ingress:\n      provider: x\n    a: 1"},
		"flatNoEOL":  {"name: lab\nprovider: pve", "artifacts.tls.mode", "name: lab\nprovider: pve\nartifacts:\n  tls:\n    mode: x"},
		"emptyComment": {
			lab + "        artifacts: # later\n        other: 1\n", "artifacts.cpu",
			lab + "        artifacts: # later\n            cpu: x\n        other: 1\n",
		},
	} {
		for eolName, eol := range map[string]string{"lf": "\n", "crlf": "\r\n"} {
			crlf := func(s string) string { return strings.ReplaceAll(s, "\n", eol) }

			got, err := config.EditBloc([]byte(crlf(c.in)), "lab", "config.yml", []config.BlocEdit{{Path: strings.Split(c.path, "."), Value: "x"}})
			// A file of one line has no line break of its own to copy.
			if err != nil || (string(got) != crlf(c.want) && strings.Contains(c.in, "\n")) {
				t.Errorf("%s %s: %v\n got %q\nwant %q", name, eolName, err, got, crlf(c.want))
			}
		}
	}
}

// A key that the file spells with an escape is not found in its text, and
// the refusal gives its place and not its name.
func TestEditBlocGivesThePlaceOfAKeyItCannotFind(t *testing.T) {
	t.Parallel()

	body := "blocs:\n  lab:\n    artifacts:\n      \"MADEUPK\\x45Y\": 1\n"

	out, err := config.EditBloc([]byte(body), "lab", "config.yml", []config.BlocEdit{{Path: []string{"artifacts", "cpu"}, Value: "x"}})
	if !errors.Is(err, config.ErrBlocEditUnsafe) || out != nil {
		t.Fatalf("%q, err = %v, want ErrBlocEditUnsafe", out, err)
	}

	if strings.Contains(err.Error(), "MADEUP") {
		t.Errorf("err = %v, want no name from the file", err)
	}

	if !strings.Contains(err.Error(), "line 4, column 7") {
		t.Errorf("err = %v, want the place of the key", err)
	}
}
