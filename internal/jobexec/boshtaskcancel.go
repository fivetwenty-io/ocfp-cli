package jobexec

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// verbBOSHTaskCancel is the verb that cancels one task of a director's. It
// holds no lock of the environment's, because the run that it stops holds
// that lock.
const verbBOSHTaskCancel = "bosh.task-cancel"

// envBOSHTask names the task to cancel by its number. Each director counts
// its own tasks, so the environment says whose task it is.
const envBOSHTask = "OCFP_BOSH_TASK"

// boshTaskID is a task's number.
var boshTaskID = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

func boshTaskCancelArgs(value boshValue) ([]string, error) {
	task := value(envBOSHTask)
	if !boshTaskID.MatchString(task) {
		return nil, errors.New("the request names no task to cancel")
	}

	return []string{"bosh", "--self", "cancel-task", "-n", task}, nil
}

// boshTask is a task as the director lists it.
type boshTask struct {
	state, deployment, description string
}

// readBOSHTask finds a task among those the director has not ended, of every
// type. It refuses a task that the list shows as ended.
func readBOSHTask(ctx context.Context, ask genesisAsk, target, id string) (boshTask, error) {
	rows, err := boshList(ctx, ask, target, "tasks", "--all")
	if err != nil {
		return boshTask{}, err
	}

	i := slices.IndexFunc(rows, func(r map[string]any) bool { return rowString(r, "id") == id })
	if i < 0 {
		return boshTask{}, refuseTaskEnded()
	}

	task := boshTask{
		state:       rowString(rows[i], "state"),
		deployment:  rowString(rows[i], "deployment"),
		description: rowString(rows[i], "description"),
	}

	if task.state != "queued" && task.state != "processing" && !task.canceling() {
		return boshTask{}, refuseTaskEnded()
	}

	return task, nil
}

// mayCancel refuses a task that may create, change, or delete a director,
// which a cancel could leave half built with nothing to repair it. Such a
// task is one on a director's own deployment, or one that the director does
// not say enough about to tell.
func (t boshTask) mayCancel() error {
	switch {
	case t.deployment == directorKind || strings.HasSuffix(t.deployment, "-"+directorKind):
		return mgmtenv.Refuse(codeBOSHTaskBuildsDirector, "this task works on a director's own deployment, and a cancel could leave that director half built; let the task end")
	case t.deployment == "" && !changesNoDeployment(t.description):
		return mgmtenv.Refuse(codeBOSHTaskBuildsDirector, "the director does not say which deployment this task works on, so it may be a director's own; let the task end")
	}

	return nil
}

// canceling reports whether someone canceled the task already and it has yet
// to stop. Two of BOSH's states begin with "cancel", both spelled the British
// way. The one that ends in "ing" is a task that is still stopping, and the
// one that ends in "ed" is a task that has stopped, which counts as ended.
func (t boshTask) canceling() bool {
	return strings.HasPrefix(t.state, "cancel") && strings.HasSuffix(t.state, "ing")
}

// changesNoDeployment reports whether a task that the director describes in
// these words works on what the director itself holds, and on no deployment.
func changesNoDeployment(description string) bool {
	switch description {
	case "create release", "create stemcell", "clean up", "clean up all", "delete orphan disks", "delete orphan networks":
		return true
	}

	return strings.HasPrefix(description, "delete release: ") || strings.HasPrefix(description, "delete stemcell: ")
}

func refuseTaskEnded() *mgmtenv.Refusal {
	return mgmtenv.Refuse(codeBOSHTaskNotRunning, "the director has no such task waiting or running, so there is nothing to cancel; read its tasks again")
}

// The bosh.task-cancel verb registers itself in the verb table.
var _ = registerVerb(verbs, &verbErrs, verb{name: verbBOSHTaskCancel, cancelBudget: boshOpBudget, run: runBOSHTaskCancel})

// runBOSHTaskCancel asks the director to cancel the task. The director only
// marks it, and the task ends at its next safe point, so the run ends before
// the task does.
func runBOSHTaskCancel(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	check := func(ctx context.Context, ask genesisAsk, target string) error {
		task, err := readBOSHTask(ctx, ask, target, os.Getenv(envBOSHTask))
		if err != nil {
			return err
		}

		err = task.mayCancel()
		if err != nil || !task.canceling() {
			return err
		}

		err = j.Log("stdout", verbBOSHTaskCancel+": the director is already canceling this task")
		if err != nil {
			return err
		}

		return errNothingToRun
	}

	return runBOSHOpWith(ctx, j, verbBOSHTaskCancel, false, boshTaskCancelArgs, boshHooks{check: check})
}
