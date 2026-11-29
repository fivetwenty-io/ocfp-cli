package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// TestLoadKeepsTheSourcePath pins that a loaded bloc remembers the file it
// came from, which the enrollment reads to find the workstation's other
// blocs, and that the path never reaches a saved config.
func TestLoadKeepsTheSourcePath(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yml")

	err := os.WriteFile(path, []byte("blocs:\n  test:\n    name: test\n    provider: stackit\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadWithParams(path, "test")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.SourcePath != path {
		t.Errorf("SourcePath = %q, want %q", cfg.SourcePath, path)
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(out), path) {
		t.Error("the source path reached the marshaled config")
	}
}

// TestBastionWorkerHasNoBundle pins that the worker bundle setting is
// gone: the worker settings hold only the enrollment address.
func TestBastionWorkerHasNoBundle(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeFor[config.BastionWorkerConfig]()
	if typ.NumField() != 1 || typ.Field(0).Name != "Enrollment" {
		t.Errorf("BastionWorkerConfig has fields beyond Enrollment: %v", typ)
	}
}

// TestBastionWorkerEnrollmentBinds pins the YAML key the operator writes
// to name the enrollment address.
func TestBastionWorkerEnrollmentBinds(t *testing.T) {
	t.Parallel()

	var b config.Bastion
	if err := yaml.Unmarshal([]byte("worker:\n  enrollment: https://ui.example.com/#/enroll/v1/e30\n"), &b); err != nil {
		t.Fatal(err)
	}

	if b.Worker.Enrollment != "https://ui.example.com/#/enroll/v1/e30" {
		t.Errorf("Worker.Enrollment = %q", b.Worker.Enrollment)
	}
}

// TestBastionWorkerEnrollmentSetting pins the order of the two settings
// the bloc itself carries: the environment wins over the bloc's config.
func TestBastionWorkerEnrollmentSetting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, config, env, want, source string
	}{
		{"config only", "https://a.example.com/x", "", "https://a.example.com/x", "bastion.worker.enrollment"},
		{"environment wins", "https://a.example.com/x", " https://b.example.com/y ", "https://b.example.com/y", config.EnvWorkerEnrollment},
		{"blank is unset", "  ", "", "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			w := config.BastionWorkerConfig{Enrollment: tc.config}
			got, source := w.EnrollmentSetting(func(key string) string {
				if key == config.EnvWorkerEnrollment {
					return tc.env
				}

				return ""
			})

			if got != tc.want || source != tc.source {
				t.Errorf("EnrollmentSetting() = %q, %q, want %q, %q", got, source, tc.want, tc.source)
			}
		})
	}
}

// TestBastionWorkerEnrollmentEnvName pins the variable's name, which the
// registration screen's bootstrap command spells out.
func TestBastionWorkerEnrollmentEnvName(t *testing.T) {
	t.Parallel()

	if config.EnvWorkerEnrollment != "OCFP_WORKER_ENROLLMENT" {
		t.Errorf("EnvWorkerEnrollment = %q", config.EnvWorkerEnrollment)
	}
}
