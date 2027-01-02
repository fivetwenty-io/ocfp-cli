package commands

import (
	"strings"
	"testing"
)

// The loaded configuration names blocs that have no tagged guest yet, and a
// teardown must still tell their guests from its own.
func TestTeardownCommandKnowsTheConfiguredBlocs(t *testing.T) {
	fake := newTdcPVE()
	fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}
	fake.data["/nodes/pve1/qemu"] = []interface{}{
		map[string]interface{}{"vmid": 201, "name": "lab-one-two-worker", "status": "running"},
		map[string]interface{}{"vmid": 102, "name": "lab-one-worker", "status": "running"},
	}

	_, err := tdcRunWith(t, fake, "", func() {}, "--nuke", "--force")
	if err == nil || !strings.Contains(err.Error(), "lab-one-worker") {
		t.Fatalf("teardown error = %v, want one that names lab-one-worker", err)
	}

	if strings.Contains(err.Error(), "lab-one-two") {
		t.Errorf("teardown error = %v, want nothing of lab-one-two", err)
	}
}
