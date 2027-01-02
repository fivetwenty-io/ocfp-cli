package jobexec

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// The jobs that run bosh create-env or delete-env are the management
// director's create and delete, and a deploy of the management director that
// either deploy verb runs.
func TestWhichJobsRunCreateEnv(t *testing.T) {
	t.Parallel()

	deploy := func(env, deployment string) map[string]string {
		m := map[string]string{envGenesisEnv: env}
		if deployment != "" {
			m[envGenesisDeployment] = deployment
		}

		return m
	}

	for _, c := range []struct {
		name, verb string
		env        map[string]string
		want       bool
	}{
		{"mgmt create", verbMgmtCreate, nil, true},
		{"mgmt delete", verbTeardownMgmtBosh, nil, true},
		{"deploy of the mgmt director", verbGenesisDeploy, deploy("lab-mgmt", "lab-mgmt-bosh"), true},
		{"deploy of a mgmt env with no deployment named", verbGenesisDeploy, deploy("lab-mgmt", ""), true},
		{"deploy of a mgmt service", verbGenesisDeploy, deploy("lab-mgmt", "lab-mgmt-vault"), false},
		{"deploy of the ocf director", verbGenesisDeploy, deploy("lab-ocf", "lab-ocf-bosh"), false},
		{"recreate of the mgmt director", verbGenesisDeployRecreate, deploy("lab-mgmt", "lab-mgmt-bosh"), true},
		{"recreate of a mgmt env with no deployment named", verbGenesisDeployRecreate, deploy("lab-mgmt", ""), true},
		{"recreate of a mgmt service", verbGenesisDeployRecreate, deploy("lab-mgmt", "lab-mgmt-vault"), false},
		{"recreate of the ocf director", verbGenesisDeployRecreate, deploy("lab-ocf", "lab-ocf-bosh"), false},
		{"diff of the mgmt director", verbGenesisDiff, deploy("lab-mgmt", "lab-mgmt-bosh"), false},
		{"sweep of the mgmt director", verbTeardownSweepMgmtDirector, nil, false},
		{"noop", "noop", nil, false},
	} {
		v, ok := verbs[c.verb]
		if !ok {
			t.Fatalf("%s: no verb %s", c.name, c.verb)
		}

		if got := v.runsCreateEnv(c.env); got != c.want {
			t.Errorf("%s: runsCreateEnv = %v, want %v", c.name, got, c.want)
		}
	}
}

// A run records in its status that nothing may cancel it, since a cancel
// request names no verb.
func TestARunRecordsThatItTakesNoCancel(t *testing.T) {
	t.Parallel()

	for _, createEnv := range []bool{true, false} {
		root := spoolRoot(t)
		rc := newRun(t, storeWith(t, liveRecord()), root, signedRequest(t, goodRequest()))

		v := verb{
			name:         "noop",
			cancelBudget: time.Second,
			run: func(context.Context, Job, func() (string, error)) (int, error) {
				return 0, nil
			},
		}
		if createEnv {
			v.createEnv = alwaysCreateEnv
		}

		rc.opts.verbs = map[string]verb{"noop": v}
		must(t, rc.run(t))

		s, err := OpenSpool(root, "job-0001")
		must(t, err)

		st, ok, err := s.readStatus()
		if err != nil || !ok || st.NoCancel != createEnv {
			t.Fatalf("status = %+v, %v, %v; want NoCancel %v", st, ok, err, createEnv)
		}
	}
}

// A cancel of a running job that runs create-env or delete-env is refused,
// and writes no marker, since a run that stopped partway could leave the
// director half built or half deleted.
func TestACancelOfACreateEnvJobIsRefused(t *testing.T) {
	t.Parallel()

	root := spoolRoot(t)
	st := runningStatus(os.Getpid())
	st.WireContract, st.NoCancel = progress.WireContract, true

	s := partialSpool(t, root, st)
	release := holdOut(t, s)

	defer release()

	rc := cancelRun(t, storeWith(t, liveRecord()), root)
	wantRefusal(t, rc.run(t), progress.CodeJobNotCancelable)
	wantRefusalStream(t, rc.stdout.Bytes(), progress.CodeJobNotCancelable, "job-0001")
	wantNoPath(t, filepath.Join(s.Dir, cancelFile))
}

// A cancel of a deploy that recreates VMs is refused while it deploys the
// management director, and works on any other deployment.
func TestACancelOfARecreateStopsAllButTheMgmtDirector(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		env, deployment string
		refused         bool
	}{
		{"lab-mgmt", "lab-mgmt-bosh", true},
		{"lab-mgmt", "lab-mgmt-vault", false},
		{"lab-ocf", "lab-ocf-bosh", false},
		{"lab-ocf", "lab-ocf-cf", false},
	} {
		root := spoolRoot(t)
		s, finish := liveSpool(t, root)

		st, ok, err := s.readStatus()
		if err != nil || !ok {
			t.Fatalf("status = %v, %v", ok, err)
		}

		st.NoCancel = verbs[verbGenesisDeployRecreate].runsCreateEnv(map[string]string{
			envGenesisEnv: c.env, envGenesisDeployment: c.deployment, envGenesisDeployMode: "recreate",
		})
		must(t, s.WriteStatus(st))

		rc := cancelRun(t, storeWith(t, liveRecord()), root)
		rc.clock.onWait = func(int) { finish() }

		err = rc.run(t)
		marker := filepath.Join(s.Dir, cancelFile)

		if c.refused {
			wantRefusal(t, err, progress.CodeJobNotCancelable)
			wantNoPath(t, marker)

			continue
		}

		if err != nil {
			t.Errorf("%s: a cancel = %v", c.deployment, err)
		}

		if _, err := os.Stat(marker); err != nil {
			t.Errorf("%s: the cancel left no marker: %v", c.deployment, err)
		}
	}
}
