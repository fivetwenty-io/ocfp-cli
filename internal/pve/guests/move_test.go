package guests

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	movePath = "/nodes/pve2/qemu/3201"
	hostCPU  = `{"cpuinfo":{"model":"EPYC 7443","flags":"fpu sse avx2"}}`
	allFast  = `[{"storage":"fast","shared":1,"active":1,"enabled":1},{"storage":"local","shared":0,"active":1,"enabled":1}]`
	allBr    = `[{"iface":"vmbr0","type":"bridge"},{"iface":"ocfp","type":"vnet"}]`
)

// movePVE is a cluster where the running guest 3201 on pve2 can go to pve1
// and pve4, and pve3 is down.
func movePVE() *fakePVE {
	f := labPVE()
	f.paths[movePath+"/config"] = `{"digest":"d1","scsi0":"fast:vm-3201-disk-0,size=32G","ide2":"none,media=cdrom","net0":"virtio=BC:24:11:00:00:09,bridge=ocfp","net1":"virtio=BC:24:11:00:00:0A","serial0":"socket","cpu":"host","cipassword":"` + fixtureSecret + `"}`
	f.paths[movePath+"/status/current"] = `{"status":"running","qmpstatus":"running"}`
	f.paths[movePath+"/migrate"] = `{"running":1,"local_disks":[],"local_resources":[],"mapped-resources":[],"not_allowed_nodes":{}}`
	f.paths["/cluster/ha/resources"] = `[{"sid":"vm:3100"},{"sid":"ct:3201"}]`
	f.paths["/nodes"] = `[
		{"node":"pve4","status":"online","maxcpu":8,"mem":0,"maxmem":107374182400},
		{"node":"pve1","status":"online","maxcpu":4,"mem":93415538688,"maxmem":107374182400},
		{"node":"pve2","status":"online","maxcpu":1,"mem":107374182400,"maxmem":107374182400},
		{"node":"pve3","status":"offline","maxcpu":8,"mem":0,"maxmem":107374182400}
	]`

	for _, node := range []string{"pve1", "pve2", "pve4"} {
		f.paths["/nodes/"+node+"/storage"] = allFast
		f.paths["/nodes/"+node+"/network"] = allBr
		f.paths["/nodes/"+node+"/status"] = hostCPU
	}

	return f
}

// moved is where the guest 3201 of f can go.
func moved(t *testing.T, f *fakePVE, only string) (Move, error) {
	t.Helper()

	got := mustRead(t, f).Guests
	at := slices.IndexFunc(got, func(g Guest) bool { return g.VMID == 3201 })

	move, err := ReadMove(t.Context(), dialed(t, f), got[at], only)

	b, _ := json.Marshal(move)
	if strings.Contains(string(b)+fmt.Sprint(err), fixtureSecret) {
		t.Errorf("the answer or its error repeats a secret: %s, %v", b, err)
	}

	for _, path := range f.reads {
		if strings.HasPrefix(path, "POST") {
			t.Errorf("the read asked for a change: %s", path)
		}
	}

	return move, err
}

func TestReadMoveSaysWhereAGuestCanGo(t *testing.T) {
	t.Parallel()

	// pve1 has exactly the room that the guest takes, apart from its reserve.
	want := Move{VMID: 3201, Targets: []Target{{Node: "pve1"}, {Node: "pve3", Reason: ReasonOffline}, {Node: "pve4"}}}

	got, err := moved(t, movePVE(), "")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the move is %+v, %v, want %+v", got, err, want)
	}

	f := movePVE()

	got, err = moved(t, f, "pve4")
	if err != nil || !reflect.DeepEqual(got.Targets, []Target{{Node: "pve4"}}) {
		t.Errorf("the move to one node is %+v, %v", got, err)
	}

	if slices.Contains(f.reads, "/nodes/pve1/storage") {
		t.Error("a move to pve4 asked for the storages of pve1")
	}

	for _, node := range []string{"pve2", "pve9"} {
		if got, err = moved(t, movePVE(), node); err != nil || len(got.Targets) != 0 {
			t.Errorf("a move to %s gives %+v, %v", node, got, err)
		}
	}
}

func TestReadMoveNamesWhatRulesOutANode(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		path, old, new string
		want           Reason
	}{
		"its state is unknown":   {"/nodes", `"pve4","status":"online"`, `"pve4","status":"unknown"`, ReasonOffline},
		"it has too few CPUs":    {"/nodes", `"maxcpu":8,"mem":0`, `"maxcpu":3,"mem":0`, ReasonNoRoom},
		"a byte is missing":      {"/nodes", `"maxcpu":8,"mem":0,`, `"maxcpu":8,"mem":93415538689,`, ReasonNoRoom},
		"nobody says what is in": {"/nodes", `"maxcpu":8,"mem":0,`, `"maxcpu":8,`, ReasonNoRoom},
		"it has no such storage": {"/nodes/pve4/storage", `"fast"`, `"slow"`, ReasonStorage},
		"the storage is down":    {"/nodes/pve4/storage", `"shared":1,"active":1`, `"shared":1,"active":0`, ReasonStorage},
		"the storage is off":     {"/nodes/pve4/storage", `"active":1,"enabled":1`, `"active":1,"enabled":0`, ReasonStorage},
		"it is another storage":  {"/nodes/pve4/storage", `"shared":1`, `"shared":0`, ReasonStorage},
		"it has no such bridge":  {"/nodes/pve4/network", `"ocfp"`, `"other"`, ReasonBridge},
		"its CPU is another":     {"/nodes/pve4/status", `7443`, `7343`, ReasonCPU},
		"its CPU lacks a flag":   {"/nodes/pve4/status", ` avx2`, ``, ReasonCPU},
		"it gives no CPU flags":  {"/nodes/pve4/status", `"flags":"fpu sse avx2"`, `"flags":""`, ReasonUnread},
		"its storages fail":      {"/nodes/pve4/storage", allFast, `7`, ReasonUnread},
		"its bridges fail":       {"/nodes/pve4/network", allBr, `7`, ReasonUnread},
		"Proxmox VE misses one":  {movePath + "/migrate", `"not_allowed_nodes":{}`, `"not_allowed_nodes":{"pve4":{"unavailable_storages":["fast"]}}`, ReasonStorage},
		"Proxmox VE refuses it":  {movePath + "/migrate", `"not_allowed_nodes":{}`, `"not_allowed_nodes":{"pve4":{"why":"` + fixtureSecret + `"}}`, ReasonRefused},
	} {
		f := movePVE()
		body := strings.Replace(f.paths[c.path], c.old, c.new, 1)

		if body == f.paths[c.path] {
			t.Fatalf("%s changes nothing", name)
		}

		f.paths[c.path] = body

		got, err := moved(t, f, "pve4")
		if err != nil || got.Held != "" || !reflect.DeepEqual(got.Targets, []Target{{Node: "pve4", Reason: c.want}}) {
			t.Errorf("when %s: %+v, %v, want %s", name, got, err, c.want)
		}
	}
}

func TestReadMoveNamesWhatHoldsAGuest(t *testing.T) {
	t.Parallel()

	config := func(key, value string) [3]string {
		return [3]string{movePath + "/config", `"digest"`, fmt.Sprintf("%q:%q,\"digest\"", key, value)}
	}

	for name, c := range map[string]struct {
		change [3]string
		want   Held
	}{
		"a disk of its node":        {config("scsi1", "local:vm-3201-disk-1,size=1G"), HeldVolume},
		"an ISO of its node":        {config("ide0", "local:iso/env.iso,media=cdrom"), HeldVolume},
		"an unused disk":            {config("unused0", "local:vm-3201-disk-9"), HeldVolume},
		"an EFI disk":               {config("efidisk0", "file=local:vm-3201-disk-8"), HeldVolume},
		"a storage nobody lists":    {config("scsi1", "gone:vm-3201-disk-1"), HeldVolume},
		"a saved state":             {config("vmstate", "local:vm-3201-state-x"), HeldVolume},
		"a disk by its path":        {config("scsi1", "/dev/disk/by-id/x,size=1G"), HeldDevice},
		"the node's own CD drive":   {config("ide0", "cdrom,media=cdrom"), HeldDevice},
		"a PCI device":              {config("hostpci0", "0000:01:00.0"), HeldDevice},
		"a mapped PCI device":       {config("hostpci0", "mapping=gpu"), HeldDevice},
		"a USB device":              {config("usb0", "host=1234:5678"), HeldDevice},
		"a serial port":             {config("serial1", "/dev/ttyS0"), HeldDevice},
		"a folder of its node":      {config("virtiofs0", "dirid=x"), HeldDevice},
		"a path for QEMU":           {config("args", "-drive file=/dev/sdb"), HeldDevice},
		"a cloud-init snippet":      {config("cicustom", "user=fast:snippets/u.yml,network=local:snippets/n.yml"), HeldSnippet},
		"a hook script":             {config("hookscript", "local:snippets/h.pl"), HeldSnippet},
		"a disk of a snapshot":      {[3]string{movePath + "/migrate", `"local_disks":[]`, `"local_disks":[{"volid":"local:x"}]`}, HeldVolume},
		"a device PVE knows of":     {[3]string{movePath + "/migrate", `"local_resources":[]`, `"local_resources":["rng0"]`}, HeldDevice},
		"a mapped one PVE knows of": {[3]string{movePath + "/migrate", `"mapped-resources":[]`, `"mapped-resources":["usb0"]`}, HeldDevice},
		"its HA rules":              {[3]string{"/cluster/ha/resources", `"ct:3201"`, `"vm:3201"`}, HeldHA},
		"that it is paused":         {[3]string{movePath + "/status/current", `"qmpstatus":"running"`, `"qmpstatus":"paused"`}, HeldState},
	} {
		f := movePVE()
		body := strings.Replace(f.paths[c.change[0]], c.change[1], c.change[2], 1)

		if body == f.paths[c.change[0]] {
			t.Fatalf("%s changes nothing", name)
		}

		f.paths[c.change[0]] = body

		got, err := moved(t, f, "")
		if err != nil || !reflect.DeepEqual(got, Move{VMID: 3201, Held: c.want, Targets: []Target{}}) {
			t.Errorf("with %s: %+v, %v, want %s", name, got, err, c.want)
		}
	}
}

// TestReadMoveComparesTheCPUOnlyWhenItMatters holds a guest with a CPU of
// its own, or one that is stopped, to go to any CPU.
func TestReadMoveComparesTheCPUOnlyWhenItMatters(t *testing.T) {
	t.Parallel()

	for cpu, want := range map[string]Reason{
		"host": ReasonCPU, "host,flags=+aes": ReasonCPU, "cputype=max": ReasonCPU, "custom-mine": ReasonCPU,
		"x86-64-v2-AES": "", "cputype=kvm64,flags=+aes": "",
	} {
		f := movePVE()
		f.paths[movePath+"/config"] = strings.Replace(f.paths[movePath+"/config"], `"cpu":"host"`, `"cpu":"`+cpu+`"`, 1)
		f.paths["/nodes/pve4/status"] = strings.Replace(hostCPU, "7443", "7343", 1)

		if got, err := moved(t, f, "pve4"); err != nil || len(got.Targets) != 1 || got.Targets[0].Reason != want {
			t.Errorf("with the CPU %s: %+v, %v, want %q", cpu, got, err, want)
		}
	}

	f := movePVE()
	f.paths["/cluster/resources"] = strings.Replace(f.paths["/cluster/resources"], `"node":"pve2","status":"running"`, `"node":"pve2","status":"stopped"`, 1)
	f.paths[movePath+"/status/current"] = `{"status":"stopped","qmpstatus":"stopped"}`
	delete(f.paths, "/nodes/pve4/status")

	if got, err := moved(t, f, "pve4"); err != nil || len(got.Targets) != 1 || got.Targets[0].Reason != "" {
		t.Errorf("a stopped guest: %+v, %v", got, err)
	}
}

// TestReadMoveFailsOnAPartItCannotRead covers each read about the guest or
// its own node, without which nobody knows where it can go.
func TestReadMoveFailsOnAPartItCannotRead(t *testing.T) {
	t.Parallel()

	for _, path := range []string{
		movePath + "/status/current", movePath + "/migrate", "/cluster/ha/resources", "/nodes", "/nodes/pve2/storage", "/nodes/pve2/status",
	} {
		for _, body := range []string{"", "null", `"x"`} {
			f := movePVE()

			delete(f.paths, path)

			if body != "" {
				f.paths[path] = body
			}

			// A guest whose state has no second word, and a node with no
			// shared storage, are answers of their own.
			if body == "null" && (strings.HasSuffix(path, "current") || strings.HasSuffix(path, "storage")) {
				continue
			}

			var coded *Error
			if got, err := moved(t, f, ""); !errors.As(err, &coded) || got.Targets != nil {
				t.Errorf("with %q for %s: %+v, %v", body, path, got, err)
			}
		}
	}
}

func TestAtNeedsTheStateAndNoLock(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]bool{
		`{"status":"running"}`:                  true,
		`{"status":"running","lock":"migrate"}`: false,
		`{"status":"stopped"}`:                  false,
	} {
		f := labPVE()
		f.paths["/nodes/pve4/qemu/3201/status/current"] = body

		if got, err := At(t.Context(), dialed(t, f), "pve4", 3201, StateRunning); err != nil || got != want {
			t.Errorf("with %s: %t, %v", body, got, err)
		}
	}

	if _, err := At(t.Context(), dialed(t, labPVE()), "pve4", 3201, StateRunning); err == nil {
		t.Error("a node without the guest gives no error")
	}
}
