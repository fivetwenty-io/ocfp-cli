package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

func TestBlocConfigShowWritesOneJSONLine(t *testing.T) {
	var read []string

	cmd := newBlocConfigCmd(func(_, bloc string) (jobexec.BlocDefinition, error) {
		read = append(read, bloc)

		return jobexec.BlocDefinition{Format: 1, Bloc: bloc, Valid: true}, nil
	}, func() string { return "lab" })

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetArgs([]string{"show", "--output", "json"})

	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	var got jobexec.BlocDefinition
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}

	if got.Bloc != "lab" || strings.Count(out.String(), "\n") != 1 || len(read) != 1 {
		t.Fatalf("got %q, read %v", out.String(), read)
	}
}

func TestBlocConfigShowFailsWithNothingOnStdout(t *testing.T) {
	cases := map[string]struct {
		bloc string
		args []string
	}{
		"no bloc":      {bloc: "", args: []string{"show"}},
		"read fails":   {bloc: "lab", args: []string{"show"}},
		"other output": {bloc: "lab", args: []string{"show", "--output", "yaml"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cmd := newBlocConfigCmd(func(string, string) (jobexec.BlocDefinition, error) {
				return jobexec.BlocDefinition{}, errors.New("no file")
			}, func() string { return tc.bloc })

			var out bytes.Buffer

			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)

			if err := cmd.Execute(); err == nil || out.Len() != 0 {
				t.Fatalf("err %v, stdout %q", err, out.String())
			}
		})
	}
}

func TestBlocConfigRenderWritesOneJSONLine(t *testing.T) {
	cmd := newBlocConfigRenderCmd(func(_, bloc string) (jobexec.BlocRender, error) {
		return jobexec.BlocRender{Format: 1, Bloc: bloc, YAML: "provider: pve\n"}, nil
	}, func() string { return "lab" })

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--output", "json"})

	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	var got jobexec.BlocRender
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}

	if got.Bloc != "lab" || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("got %q", out.String())
	}
}

func TestBlocConfigRenderFailsWithNothingOnStdout(t *testing.T) {
	cmd := newBlocConfigRenderCmd(func(string, string) (jobexec.BlocRender, error) {
		return jobexec.BlocRender{}, jobexec.ErrBlocRenderTooLarge
	}, func() string { return "lab" })

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(nil)

	if err := cmd.Execute(); !errors.Is(err, jobexec.ErrBlocRenderTooLarge) || out.Len() != 0 {
		t.Fatalf("got %v and %q", err, out.String())
	}
}
