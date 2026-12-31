package jobexec

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// cfKitManifest is the kit's own description, which names the IaaSes it
// builds on.
const cfKitManifest = "kit.yml"

// cfKitHooks are the hooks that dispatch a kit's features, under the names
// that kits old and new give them. A kit dispatches each feature it knows
// by its quoted name, and fails on one it does not know.
var cfKitHooks = []string{"hooks/blueprint.pm", "hooks/blueprint", "hooks/features.pm", "hooks/features"}

// cfKitFileLimit caps how much of one kit file the check reads.
const cfKitFileLimit = 8 << 20

// cfIaaS is the IaaS that the CF env builds on, as a kit's supports list
// names it.
const cfIaaS = "pve"

// checkKit refuses a kit that cannot render the CF env: one that does not
// build on Proxmox VE, or does not know a feature the env names. It reads
// the kit that genesis will build from, which is the checkout linked into
// the repository in dev mode and the pinned release's tarball otherwise, so
// the refusal comes before genesis generates any secret for the env.
func (x *cfRun) checkKit() error {
	which, files, err := x.kitFiles()
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the %s cannot be read as a kit: %s", which, quote(err.Error()))
	}

	manifest, ok := files[cfKitManifest]
	if !ok {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the %s holds no %s", which, cfKitManifest)
	}

	var kit struct {
		Supports []string `yaml:"supports"`
	}

	err = yaml.Unmarshal(manifest, &kit)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed, "the %s's %s does not parse: %s", which, cfKitManifest, quote(err.Error()))
	}

	if !slices.Contains(kit.Supports, cfIaaS) {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed,
			"the %s does not build on Proxmox VE, since its %s supports %s; the CF env needs cf %s, or a kit checkout that supports %s",
			which, cfKitManifest, supported(kit.Supports), blocenv.CFKitVersion, cfIaaS)
	}

	var hooks strings.Builder
	for _, h := range cfKitHooks {
		hooks.Write(files[h])
	}

	var unknown []string

	for _, f := range x.cf.Features {
		if !strings.Contains(hooks.String(), "'"+f+"'") && !strings.Contains(hooks.String(), `"`+f+`"`) {
			unknown = append(unknown, f)
		}
	}

	if len(unknown) > 0 {
		return mgmtenv.Refuse(blocenv.CodeCFPreflightFailed,
			"the %s does not know the CF env's features %s; the CF env needs cf %s, or a kit checkout that knows them",
			which, strings.Join(unknown, ", "), blocenv.CFKitVersion)
	}

	return nil
}

// supported says which IaaSes a kit's supports list names.
func supported(iaases []string) string {
	if len(iaases) == 0 {
		return "none"
	}

	return "only " + strings.Join(iaases, ", ")
}

// kitFiles reads the kit's manifest and feature hooks, by their paths in
// the kit, and says which kit it read. A hook the kit lacks is left out.
func (x *cfRun) kitFiles() (string, map[string][]byte, error) {
	want := append([]string{cfKitManifest}, cfKitHooks...)

	if x.in.Kit == devKit {
		which := "kit checkout in the " + x.rendered.Repo + " repository's dev directory"
		files, err := devKitFiles(filepath.Join(x.repo, devKit), want)

		return which, files, err
	}

	version := x.rendered.KitVersion
	which := fmt.Sprintf("%s kit %s in the %s repository", x.in.Kit, version, x.rendered.Repo)
	files, err := tarballKitFiles(x.kitTarball(x.in.Kit, version), want)

	return which, files, err
}

// devKitFiles reads the wanted files of the kit checkout at dir.
func devKitFiles(dir string, want []string) (map[string][]byte, error) {
	files := map[string][]byte{}

	for _, name := range want {
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name))) //nolint:gosec // a fixed name in the repository's kit checkout
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("open %s: %w", name, err)
		}

		body, err := io.ReadAll(io.LimitReader(f, cfKitFileLimit))
		_ = f.Close()

		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}

		files[name] = body
	}

	return files, nil
}

// tarballKitFiles reads the wanted files of the kit release tarball at p,
// whose entries sit under the release's own directory.
func tarballKitFiles(p string, want []string) (map[string][]byte, error) {
	f, err := os.Open(p) //nolint:gosec // the pinned release's tarball in the repository
	if err != nil {
		return nil, fmt.Errorf("open the tarball: %w", err)
	}
	defer f.Close() //nolint:errcheck // a read-only file

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("read the tarball: %w", err)
	}

	tr := tar.NewReader(gz)
	files := map[string][]byte{}

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}

		if err != nil {
			return nil, fmt.Errorf("read the tarball: %w", err)
		}

		_, name, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if !ok || h.Typeflag != tar.TypeReg || !slices.Contains(want, name) {
			continue
		}

		body, err := io.ReadAll(io.LimitReader(tr, cfKitFileLimit))
		if err != nil {
			return nil, fmt.Errorf("read %s from the tarball: %w", name, err)
		}

		files[name] = body
	}
}
