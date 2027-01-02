package commands

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// tdoStorage is a storage service in which every bucket can be read. A bucket
// is deleted unless refuse names an error for it.
type tdoStorage struct {
	cpi.StorageManager

	full    map[string]bool
	refuse  map[string]error
	deleted []string
}

func (s *tdoStorage) IsBucketEmpty(_ context.Context, id string) (bool, error) {
	return !s.full[id], nil
}

func (s *tdoStorage) DeleteBucket(_ context.Context, id string) error {
	if err := s.refuse[id]; err != nil {
		return err
	}

	s.deleted = append(s.deleted, id)

	return nil
}

type tdoCloud struct {
	cpi.Provider

	storage *tdoStorage
}

//nolint:ireturn
func (c *tdoCloud) StorageManager() cpi.StorageManager { return c.storage }

// tdoManager is a teardown of recorded buckets in the given cloud.
func tdoManager(t *testing.T, storage *tdoStorage) *TeardownManager {
	t.Helper()

	stateManager, err := state.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = stateManager.Load(tdcBloc); err != nil {
		t.Fatal(err)
	}

	return NewTeardownManager(&config.Config{Name: tdcBloc}, &tdoCloud{storage: storage}, stateManager,
		&TeardownOptions{BlocName: tdcBloc, Force: true})
}

func tdoBuckets(names ...string) []*ResourceToDelete {
	buckets := make([]*ResourceToDelete, 0, len(names))
	for _, name := range names {
		buckets = append(buckets, &ResourceToDelete{Type: ResourceBucket, ID: name, Name: name})
	}

	return buckets
}

// A bucket that isn't empty stays unless --empty is given. That is what the
// help promises, so it isn't a failure, but the teardown isn't called
// successful either and the bucket is named.
func TestTeardown_ABucketLeftInPlaceIsNoFailure(t *testing.T) {
	storage := &tdoStorage{full: map[string]bool{"lab-one-full": true}}
	manager := tdoManager(t, storage)

	deleted, failed := manager.executeResourceDeletion(context.Background(),
		tdoBuckets("lab-one-full", "lab-one-empty"), logger.Get())
	if deleted != 1 || len(failed) != 0 {
		t.Fatalf("deleted %d and failed %d, want 1 and 0", deleted, len(failed))
	}

	out := captureStdout(t, manager.tellFinished)
	if !strings.Contains(out, "bucket lab-one-full") || strings.Contains(out, "successfully") {
		t.Errorf("the closing message doesn't say what was left in place:\n%s", out)
	}
}

// Only what is still there after the second pass is named as failed.
func TestTeardown_NamesOnlyWhatFailedTwice(t *testing.T) {
	storage := &tdoStorage{refuse: map[string]error{"lab-one-stuck": errors.New("refused")}}
	manager := tdoManager(t, storage)

	deleted, failed := manager.executeResourceDeletion(context.Background(),
		tdoBuckets("lab-one-stuck", "lab-one-fine"), logger.Get())
	if deleted != 1 || len(failed) != 1 || failed[0].Name != "lab-one-stuck" {
		t.Fatalf("deleted %d and failed %v, want 1 and lab-one-stuck", deleted, failed)
	}

	err := incompleteError(failed)
	if err == nil || strings.Contains(err.Error(), "lab-one-fine") {
		t.Errorf("the error names a bucket that was deleted: %v", err)
	}
}

// A teardown that can't delete something says so with its exit code, and names
// what is still there.
func TestTeardownCommand_FailsWhenADeletionFails(t *testing.T) {
	fake := newTdcPVE()
	fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}
	fake.data["/cluster/firewall/groups"] = []interface{}{map[string]interface{}{"group": "lab-one-bosh"}}
	fake.status["/cluster/firewall/groups/lab-one-bosh"] = http.StatusForbidden

	out, err := tdcRun(t, fake, "", []*state.Resource{tdcSecurityGroup()}, "--force")
	if !errors.Is(err, ErrTeardownIncomplete) {
		t.Fatalf("teardown error = %v, want ErrTeardownIncomplete", err)
	}

	if want := "security_group lab-one-bosh"; !strings.Contains(err.Error(), want) {
		t.Errorf("the error doesn't name %q: %v", want, err)
	}

	if strings.Contains(out, "completed") {
		t.Errorf("the output claims the teardown completed:\n%s", out)
	}

	if !strings.Contains(out, "0/1 resources deleted") {
		t.Errorf("the output lacks the summary:\n%s", out)
	}
}

// tdoGuest is the bloc's bastion as the state file records it.
func tdoGuest() *state.Resource {
	return &state.Resource{ID: "101", Type: "compute_instance", Name: "lab-one-bastion", Provider: "pve"}
}

// A recorded guest that somebody already removed is not a failed deletion, or
// every later teardown of the bloc would fail over it.
func TestTeardownCommand_TakesAMissingGuestAsDeleted(t *testing.T) {
	fake := newTdcPVE()
	fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}

	out, err := tdcRun(t, fake, "", []*state.Resource{tdoGuest()}, "--force")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if !strings.Contains(out, "lab-one-bastion") || !strings.Contains(out, "1/1 resources deleted") {
		t.Errorf("the output doesn't count the guest as gone:\n%s", out)
	}
}

// The same refusal means something else while Proxmox still lists the guest.
func TestTeardownCommand_FailsWhenAGuestIsStillThere(t *testing.T) {
	fake := newTdcPVE()
	fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}
	fake.data["/nodes/pve1/qemu"] = []interface{}{
		map[string]interface{}{"vmid": 101, "name": "lab-one-bastion", "status": "running", "tags": "bloc--lab-one"},
	}
	fake.data["/nodes/pve1/qemu/101/config"] = map[string]interface{}{"name": "lab-one-bastion", "tags": "bloc--lab-one"}
	fake.data["/nodes/pve1/qemu/101/status/current"] = map[string]interface{}{"status": "running"}

	_, err := tdcRun(t, fake, "", []*state.Resource{tdoGuest()}, "--force")
	if !errors.Is(err, ErrTeardownIncomplete) || !strings.Contains(err.Error(), "instance lab-one-bastion (ID 101)") {
		t.Fatalf("teardown error = %v, want one that names the guest", err)
	}
}

// A dry run completes no teardown and says so, and its plan on stdout is the
// JSON that --output asks for with nothing after it.
func TestTeardownCommand_ADryRunDoesNotClaimATeardown(t *testing.T) {
	for _, resources := range [][]*state.Resource{{tdcSecurityGroup()}, nil} {
		var (
			out string
			err error
		)

		fake := newTdcPVE()
		fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}

		shown := captureStderr(t, func() {
			out, err = tdcRun(t, fake, "", resources, "--dry-run", "--output", "json")
		})
		if err != nil {
			t.Fatalf("teardown: %v", err)
		}

		if strings.Contains(out+shown, "completed") {
			t.Errorf("a dry run claims the teardown completed:\n%s%s", out, shown)
		}

		if !strings.Contains(shown, "Nothing was deleted") {
			t.Errorf("a dry run doesn't say that nothing was deleted:\n%s", shown)
		}

		if len(resources) > 0 && !json.Valid([]byte(out)) {
			t.Errorf("stdout isn't JSON:\n%s", out)
		}
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()

	orig := os.Stderr

	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}

	os.Stderr = file

	defer func() {
		os.Stderr = orig

		_ = file.Close()
	}()

	fn()

	shown, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}

	return string(shown)
}

// Only a dry run's plan is titled as one.
func TestTeardownCommand_TitlesOnlyADryRunAsOne(t *testing.T) {
	for args, want := range map[string]bool{"--dry-run": true, "--force": false} {
		fake := newTdcPVE()
		fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}

		out, err := tdcRun(t, fake, "", []*state.Resource{tdcSecurityGroup()}, args)
		if err != nil {
			t.Fatalf("teardown %s: %v", args, err)
		}

		if !strings.Contains(out, "Teardown Plan for bloc 'lab-one'") {
			t.Fatalf("teardown %s shows no plan:\n%s", args, out)
		}

		if got := strings.Contains(out, "DRY RUN"); got != want {
			t.Errorf("teardown %s says DRY RUN: %v, want %v", args, got, want)
		}
	}
}
