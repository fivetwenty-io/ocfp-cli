//go:build unix

package jobexec

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// brokenBlocConfig is a bloc config with a fault on its fifth line, and a
// made-up secret before it, on it, and after it.
const brokenBlocConfig = `blocs:
  ocfp-lab-y:
    provider: stackit
    before: MADEUPBEFORE
    on: "MADEUPON
    after: MADEUPAFTER
`

// wantPlaceAndNoContent checks that a job said where the fault is and
// repeated nothing from the file.
func wantPlaceAndNoContent(t *testing.T, got mgmtRecords, place string) {
	t.Helper()

	said := fmt.Sprintf("%+v", got)
	if strings.Contains(said, "MADEUP") {
		t.Errorf("the job repeated the file: %s", said)
	}

	if !strings.Contains(said, place) {
		t.Errorf("the job does not say %q: %s", place, said)
	}
}

// brokenFQDNsPopulator writes the base to a config file that no longer
// parses, as the real one would.
type brokenFQDNsPopulator struct{ path string }

func (p brokenFQDNsPopulator) PopulateFQDNsFromBase(base string, _ *vault.PopulateOptions, _ io.Writer) error {
	cfg := &config.Config{Name: testBlocBloc, SourcePath: p.path} //nolint:exhaustruct // only what the write reads

	err := config.SetFQDNBase(cfg, base)
	if err != nil {
		return fmt.Errorf("record fqdns.base in the bloc config: %w", err)
	}

	return nil
}

func (brokenFQDNsPopulator) Close() error { return nil }

func TestFQDNsPopulateRepeatsNothingOfAConfigThatNoLongerParses(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yml")
	must(t, os.WriteFile(path, []byte(brokenBlocConfig), 0o600))

	f := fqdnsFakeWith(t, "x.example.org")
	f.s.open = func(*config.Config, string) (fqdnsPopulator, error) { return brokenFQDNsPopulator{path}, nil }

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeFQDNsPopulateFailed)
	wantPlaceAndNoContent(t, got, path+": line 5, column ")
}

func TestHoldersSetRepeatsNothingOfAConfigThatNoLongerParses(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))
	load := f.s.config
	f.s.config = func(bloc string) (*config.Config, error) {
		cfg, err := load(bloc)
		must(t, os.WriteFile(f.cfgPath, []byte(brokenBlocConfig), 0o600))

		return cfg, err
	}

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, codeHoldersWriteFailed)
	wantPlaceAndNoContent(t, got, f.cfgPath+": line 5, column ")
}

func TestIngressTokenSetRepeatsNothingOfAConfigThatNoLongerParses(t *testing.T) {
	f := tokenFakeWith(t)
	must(t, os.WriteFile(f.file, []byte(brokenBlocConfig), 0o600))

	// The refusal is cut short, so the file is named by a short path.
	t.Chdir(filepath.Dir(f.file))
	f.cfg.SourcePath = filepath.Base(f.file)

	code, got := runTokenSet(t, f, testCFToken)
	if code == 0 {
		t.Fatalf("the write went through: %q", got.logs)
	}

	wantPlaceAndNoContent(t, got, "config.yml: line 5, column ")
}

// The director's manifest can hold credentials, so a fault in it is placed
// and never quoted.
func TestCFUpdateRepeatsNothingOfAManifestItCannotRead(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, false)
	f.write(t, "manifest.json", `{"Tables":null,"Blocks":["a: |MADEUPON\n"]}`)

	code, got := runCF(t, f, verbCFUpdate)
	if code == 0 {
		t.Fatalf("the update went through: %q", got.logs)
	}

	wantPlaceAndNoContent(t, got, "line 1, column ")
}
