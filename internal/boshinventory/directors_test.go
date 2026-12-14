package boshinventory

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDirectorEnvsListsTheKeptDirectorsInNameOrder checks that the
// directors are the environments of the bosh repository that declare their
// own name, that Keep drops the rest, and that each names its repository.
func TestDirectorEnvsListsTheKeptDirectorsInNameOrder(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	writeFile(t, root, "bosh/other-mgmt.yml", envFile("other-mgmt"))
	writeFile(t, root, "bosh/lab-ocf-extra.yml", envFile("lab-ocf-extra"))

	got, err := DirectorEnvs(root, func(env string) bool { return strings.HasPrefix(env, "lab-") })
	if err != nil {
		t.Fatal(err)
	}

	var names []string

	for _, e := range got {
		names = append(names, e.Name)

		if e.Dir != filepath.Join(root, "bosh") {
			t.Errorf("director %s is in %s, want the bosh repository", e.Name, e.Dir)
		}
	}

	if !slices.Equal(names, []string{"lab-mgmt", "lab-ocf", "lab-ocf-extra"}) {
		t.Errorf("directors = %v, want lab-mgmt, lab-ocf, and lab-ocf-extra", names)
	}
}

// TestDirectorEnvsKeepsEveryDirectorWithoutKeep checks that a nil Keep
// keeps every director.
func TestDirectorEnvsKeepsEveryDirectorWithoutKeep(t *testing.T) {
	t.Parallel()

	root := labDeployments(t)
	writeFile(t, root, "bosh/other-mgmt.yml", envFile("other-mgmt"))

	got, err := DirectorEnvs(root, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 3 || got[2].Name != "other-mgmt" {
		t.Errorf("directors = %v, want lab-mgmt, lab-ocf, and other-mgmt", got)
	}
}

// TestDirectorEnvsOfAnUnreadableDirectory checks that a deployments
// directory that cannot be listed is an error.
func TestDirectorEnvsOfAnUnreadableDirectory(t *testing.T) {
	t.Parallel()

	_, err := DirectorEnvs(filepath.Join(t.TempDir(), "absent"), nil)
	if !errors.Is(err, ErrDeploymentsUnreadable) {
		t.Fatalf("err = %v, want ErrDeploymentsUnreadable", err)
	}
}
