//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"
)

func TestBOSHResolveCarriesEachNameOnce(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		names string
		want  []string
	}{
		{"recreate_vm", []string{"--resolution=recreate_vm"}},
		{"reattach_disk,recreate_vm_without_wait", []string{"--resolution=reattach_disk", "--resolution=recreate_vm_without_wait"}},
		{"", nil},
		{"ignore", nil},
		{"recreate_vm,close", nil},
		{"recreate_vm,recreate_vm", nil},
		{"recreate_vm, reboot_vm", nil},
		{"recreate_vm,", nil},
		{"--auto", nil},
		{"Recreate_VM", nil},
		{"drop_everything", nil},
	} {
		args, err := boshCloudCheckResolveArgs(func(key string) string {
			if key != envBOSHResolutions {
				t.Errorf("the verb reads %s", key)
			}

			return c.names
		})

		if (err != nil) != (c.want == nil) {
			t.Errorf("%q gave %q, %v", c.names, args, err)

			continue
		}

		if err != nil {
			if c.names != "" && strings.Contains(err.Error(), c.names) {
				t.Errorf("%q is written out by its refusal", c.names)
			}

			continue
		}

		if want := append([]string{"bosh", "--parent", "cloud-check", "-n"}, c.want...); !slices.Equal(args, want) {
			t.Errorf("%q gave %q, want %q", c.names, args, want)
		}
	}
}

// bosh skips a problem that offers none of the names and still exits with 0,
// so a run that could have resolved nothing it found fails.
func TestBOSHResolveFailsWhenItMatchedNoProblem(t *testing.T) {
	t.Setenv(envBloc, "lab")

	const head = "Using environment 'https://10.0.0.6:25555'\n\nTask 42 done\n\n"

	for _, c := range []struct {
		name, said string
		failed     bool
	}{
		{"no problem is left", head + "#  Type  Description\n\n0 problems\n\nSucceeded\n", false},
		{"a problem that offers the name", head + "#  Type          Description\n1  missing_vm    VM for 'router/0b6c1f3e (0)' missing\n2  missing_disk  Disk 'd-1' is missing\n\nSucceeded\n", false},
		{"only problems that do not offer it", head + "#  Type          Description\n1  missing_disk  Disk 'd-1' is missing\n\nSucceeded\n", true},
		{"the same with no terminal", head + "1\tmissing_disk\tDisk 'd-1' is missing\t\n\nSucceeded\n", true},
		{"a kind of problem this ocfp does not know", head + "1\tnew_problem\tSomething new\t\n\nSucceeded\n", false},
	} {
		answerBOSH(t, map[string][2]string{"cloud-check": {c.said, "0"}})

		g := startGenesisVerb(t, "bosh.cloudcheck-resolve", map[string]string{
			envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf", envBOSHResolutions: "recreate_vm",
		}, blocRepos())

		code, lines := g.wait(t)
		refused := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+codeBOSHNothingResolved+": ") })

		if refused != c.failed || (code == 1) != c.failed {
			t.Errorf("%s: the verb exited %d with %q, want it to fail: %t", c.name, code, lines, c.failed)
		}

		if want := []string{"lab-mgmt bosh --parent cloud-check -n --resolution=recreate_vm"}; !slices.Equal(g.recorded(t, "asked"), want) {
			t.Errorf("%s: the verb ran %q, want %q", c.name, g.recorded(t, "asked"), want)
		}
	}
}

// bosh says nothing of the problems it skips, so the job's log names how
// many there were and of which kinds, and the job still succeeds.
func TestBOSHResolveSaysWhichProblemsWereLeft(t *testing.T) {
	t.Setenv(envBloc, "lab")

	const (
		gone   = "1\tmissing_vm\tVM for 'router/0b6c1f3e (0)' missing\t\n"
		disks  = "2\tmissing_disk\tDisk 'd-1' is missing\t\n3\tmissing_disk\tDisk 'd-2' is missing\t\n"
		mount  = "4\tmount_info_mismatch\tInconsistent mount information\t\n"
		newer  = "5\tnew_problem\tSomething new\t\n"
		left   = "stderr: bosh.cloudcheck-resolve: problems that offer none of the chosen resolutions, which BOSH left as they were: "
		unsure = "stderr: bosh.cloudcheck-resolve: problems of a kind that this ocfp does not know, which BOSH may have left as they were: "
	)

	for _, c := range []struct {
		name, said string
		want       []string
	}{
		{"every problem offers the name", gone, nil},
		{"some do not", gone + disks + mount, []string{left + "3 (2 missing_disk, 1 mount_info_mismatch)"}},
		{"one is of a new kind", gone + newer, []string{unsure + "1 (1 new_problem)"}},
	} {
		answerBOSH(t, map[string][2]string{"cloud-check": {c.said + "\nSucceeded\n", "0"}})

		g := startGenesisVerb(t, "bosh.cloudcheck-resolve", map[string]string{
			envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf", envBOSHResolutions: "recreate_vm",
		}, blocRepos())

		code, lines := g.wait(t)
		said := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return !strings.HasPrefix(l, "stderr: bosh.cloudcheck-resolve: problems ") })

		if code != 0 || !slices.Equal(said, c.want) {
			t.Errorf("%s: the verb exited %d and said %q, want 0 and %q", c.name, code, said, c.want)
		}
	}
}
