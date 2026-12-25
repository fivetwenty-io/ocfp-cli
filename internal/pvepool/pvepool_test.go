package pvepool

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

// labPools are the pools of the lab's Proxmox VE node: two block pools,
// a local directory with import content, and NFS pools, one of which
// allows import.
func labPools() []Pool {
	return []Pool{
		{Name: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}, Active: true, Enabled: true, Avail: 20 << 30},
		{Name: "nfs-images", Type: "nfs", Content: []string{"images", "import", "snippets", "iso"}, Shared: true, Active: true, Enabled: true, Avail: 300 << 30},
		{Name: "shared-iso", Type: "nfs", Content: []string{"vztmpl", "iso"}, Shared: true, Active: true, Enabled: true, Avail: 4791 << 30},
		{Name: "local-lvm-data", Type: "lvmthin", Content: []string{"rootdir", "images"}, Active: true, Enabled: true, Avail: 419 << 30},
		{Name: "nfs-backup", Type: "nfs", Content: []string{"backup"}, Shared: true, Active: true, Enabled: true, Avail: 300 << 30},
		{Name: "local", Type: "dir", Content: []string{"vztmpl", "import", "iso", "backup"}, Active: true, Enabled: true, Avail: 14 << 30},
	}
}

func lister(pools []Pool, err error) Lister {
	return func(Conn, string) ([]Pool, error) { return pools, err }
}

func TestStemcellPoolReplacesABlockPool(t *testing.T) {
	t.Parallel()

	got, err := StemcellPool(lister(labPools(), nil), Conn{}, "pve-0", "", "local-lvm-data")
	if err != nil {
		t.Fatal(err)
	}

	if got != "local" {
		t.Errorf("pool = %q, want the local file pool with import content, local", got)
	}
}

func TestStemcellPoolKeepsAFitPool(t *testing.T) {
	t.Parallel()

	got, err := StemcellPool(lister(labPools(), nil), Conn{}, "pve-0", "", "local")
	if err != nil {
		t.Fatal(err)
	}

	if got != "local" {
		t.Errorf("pool = %q, want the fit pool vault names, local", got)
	}
}

// A share the host cannot see as read-only, such as one the NFS server
// exports read-only, looks like any other, so a local pool is taken before
// a shared one.
func TestStemcellPoolPrefersLocalThenSpace(t *testing.T) {
	t.Parallel()

	pools := []Pool{
		{Name: "large-nfs", Type: "nfs", Content: []string{"import"}, Shared: true, Active: true, Enabled: true, Avail: 900 << 30},
		{Name: "small-dir", Type: "dir", Content: []string{"import"}, Active: true, Enabled: true, Avail: 10 << 30},
		{Name: "large-dir", Type: "dir", Content: []string{"import"}, Active: true, Enabled: true, Avail: 50 << 30},
	}

	got, err := StemcellPool(lister(pools, nil), Conn{}, "pve-0", "", "zfs-1")
	if err != nil {
		t.Fatal(err)
	}

	if got != "large-dir" {
		t.Errorf("pool = %q, want the local pool with the most space, large-dir", got)
	}

	got, err = StemcellPool(lister(pools[:1], nil), Conn{}, "pve-0", "", "")
	if err != nil || got != "large-nfs" {
		t.Errorf("with no local pool: %q, %v, want large-nfs", got, err)
	}
}

// A share mounted read-only is never picked or kept, but a pool the bloc
// config names still wins.
// A stemcell on one node's local pool may be out of the other nodes'
// reach, so a cluster's pick is a shared pool while one fits.
func TestStemcellPoolPrefersSharedOnACluster(t *testing.T) {
	t.Parallel()

	local := Pool{Name: "local", Type: "dir", Content: []string{"import"}, Active: true, Enabled: true, Clustered: true, Avail: 900 << 30}
	share := Pool{Name: "share", Type: "nfs", Content: []string{"import"}, Shared: true, Active: true, Enabled: true, Clustered: true, Avail: 10 << 30}

	got, err := StemcellPool(lister([]Pool{local, share}, nil), Conn{}, "pve-0", "", "")
	if err != nil || got != "share" {
		t.Errorf("got %q, %v, want share", got, err)
	}

	share.ReadOnly = true

	got, err = StemcellPool(lister([]Pool{local, share}, nil), Conn{}, "pve-0", "", "")
	if err != nil || got != "local" {
		t.Errorf("got %q, %v, want local when no shared pool fits", got, err)
	}
}

func TestStemcellPoolSkipsAReadOnlyPool(t *testing.T) {
	t.Parallel()

	share := Pool{Name: "cache", Type: "nfs", Content: []string{"import"}, Shared: true, Active: true, Enabled: true, Avail: 900 << 30, ReadOnly: true}
	other := Pool{Name: "rw-nfs", Type: "nfs", Content: []string{"import"}, Shared: true, Active: true, Enabled: true, Avail: 1 << 30}

	got, err := StemcellPool(lister([]Pool{share, other}, nil), Conn{}, "pve-0", "", "cache")
	if err != nil || got != "rw-nfs" {
		t.Errorf("pick = %q, %v, want rw-nfs", got, err)
	}

	_, err = StemcellPool(lister([]Pool{share}, nil), Conn{}, "pve-0", "", "cache")
	if !errors.Is(err, ErrNoStemcellPool) {
		t.Errorf("err = %v, want ErrNoStemcellPool", err)
	}

	got, err = StemcellPool(lister([]Pool{share, other}, nil), Conn{}, "pve-0", "cache", "")
	if err != nil || got != "cache" {
		t.Errorf("override = %q, %v, want cache", got, err)
	}
}

// The node's listing carries no mount options, so List reads them from the
// storage configuration.
func TestListMarksAShareMountedReadOnly(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/api2/json/nodes/pve-0/storage":
			_, _ = w.Write([]byte(`{"data":[
				{"storage":"cache","type":"nfs","content":"import","active":1,"enabled":1,"shared":1},
				{"storage":"images","type":"nfs","content":"import","active":1,"enabled":1,"shared":1},
				{"storage":"local","type":"dir","content":"import","active":1,"enabled":1,"shared":0}
			]}`))
		case "/api2/json/nodes":
			_, _ = w.Write([]byte(`{"data":[{"node":"pve-0"}]}`))
		case "/api2/json/storage":
			_, _ = w.Write([]byte(`{"data":[
				{"storage":"cache","type":"nfs","options":"vers=4.2, ro"},
				{"storage":"images","type":"nfs","options":"vers=4.2,hard"},
				{"storage":"local","type":"dir"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	pools, err := List(Conn{Host: u.Hostname(), Port: port, APIToken: "u@pve!t=s"}, "pve-0")
	if err != nil {
		t.Fatal(err)
	}

	if len(pools) != 3 || !pools[0].ReadOnly || pools[1].ReadOnly || pools[2].ReadOnly || pools[0].Clustered {
		t.Errorf("pools = %+v, want only cache read-only", pools)
	}
}

func TestStemcellPoolSkipsUnfitPools(t *testing.T) {
	t.Parallel()

	pools := []Pool{
		{Name: "no-import", Type: "dir", Content: []string{"iso"}, Active: true, Enabled: true, Avail: 1 << 40},
		{Name: "inactive", Type: "nfs", Content: []string{"import"}, Shared: true, Enabled: true, Avail: 1 << 40},
		{Name: "disabled", Type: "nfs", Content: []string{"import"}, Shared: true, Active: true, Avail: 1 << 40},
		{Name: "block", Type: "zfspool", Content: []string{"import"}, Active: true, Enabled: true, Avail: 1 << 40},
		{Name: "rbd", Type: "rbd", Content: []string{"import"}, Shared: true, Active: true, Enabled: true, Avail: 1 << 40},
	}

	_, err := StemcellPool(lister(pools, nil), Conn{}, "pve-0", "", "")
	if !errors.Is(err, ErrNoStemcellPool) {
		t.Errorf("err = %v, want ErrNoStemcellPool", err)
	}
}

func TestStemcellPoolHonorsAFitOverride(t *testing.T) {
	t.Parallel()

	got, err := StemcellPool(lister(labPools(), nil), Conn{}, "pve-0", "local", "nfs-images")
	if err != nil {
		t.Fatal(err)
	}

	if got != "local" {
		t.Errorf("pool = %q, want the override, local", got)
	}
}

func TestStemcellPoolRefusesAnUnfitOverride(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"local-lvm-data", "nfs-backup", "missing"} {
		_, err := StemcellPool(lister(labPools(), nil), Conn{}, "pve-0", name, "nfs-images")
		if !errors.Is(err, ErrUnfitOverride) {
			t.Errorf("override %s: err = %v, want ErrUnfitOverride", name, err)
		}
	}
}

func TestStemcellPoolReportsAListFailure(t *testing.T) {
	t.Parallel()

	_, err := StemcellPool(lister(nil, errors.New("connection refused")), Conn{}, "pve-0", "", "local")
	if !errors.Is(err, ErrList) {
		t.Errorf("err = %v, want ErrList", err)
	}
}

func TestConnFromCPI(t *testing.T) {
	t.Parallel()

	c, ok := ConnFromCPI(map[string]any{"api_token": "u@pve!t=s"}, "10.1.16.1", 8006, false)
	if !ok || c.APIToken != "u@pve!t=s" || c.Host != "10.1.16.1" || c.Port != 8006 {
		t.Errorf("api_token: conn %+v ok %v", c.Redacted(), ok)
	}

	c, ok = ConnFromCPI(map[string]any{"token_id": "u@pve!t", "token_secret": "s"}, "h", 8006, true)
	if !ok || c.APIToken != "u@pve!t=s" || !c.VerifySSL {
		t.Errorf("token_id: conn %+v ok %v", c.Redacted(), ok)
	}

	c, ok = ConnFromCPI(map[string]any{"username": "u@pam", "password": "p"}, "h", 8006, false)
	if !ok || c.Username != "u@pam" || c.Password != "p" {
		t.Errorf("username: conn %+v ok %v", c.Redacted(), ok)
	}

	if _, ok := ConnFromCPI(map[string]any{"username": "u@pam"}, "h", 8006, false); ok {
		t.Error("a username without a password gave a conn")
	}
}

func TestListReadsTheNodesPools(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api2/json/storage" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))

			return
		}

		if r.URL.Path == "/api2/json/nodes" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"node":"pve-0"},{"node":"pve-1"}]}`))

			return
		}

		if r.URL.Path != "/api2/json/nodes/pve-0/storage" {
			http.NotFound(w, r)

			return
		}

		if r.Header.Get("Authorization") != "PVEAPIToken=u@pve!t=s" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"storage":"local","type":"dir","content":"vztmpl,import,iso","active":1,"enabled":1,"shared":0,"avail":15453376512},
			{"storage":"nfs-images","type":"nfs","content":"images,import","active":1,"enabled":1,"shared":1,"avail":322122547200},
			{"storage":"off","type":"nfs","content":"import","active":0,"enabled":0,"shared":1}
		]}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	pools, err := List(Conn{Host: u.Hostname(), Port: port, APIToken: "u@pve!t=s"}, "pve-0")
	if err != nil {
		t.Fatal(err)
	}

	if len(pools) != 3 {
		t.Fatalf("pools = %+v, want 3", pools)
	}

	if !pools[0].Clustered || !pools[1].Clustered {
		t.Errorf("pools = %+v, want them marked as a cluster's", pools)
	}

	nfs := pools[1]
	if nfs.Name != "nfs-images" || nfs.Type != "nfs" || !nfs.Shared || !nfs.Active || !nfs.Enabled || nfs.Avail != 322122547200 {
		t.Errorf("nfs-images = %+v", nfs)
	}

	if len(nfs.Content) != 2 || nfs.Content[1] != "import" {
		t.Errorf("content = %v, want [images import]", nfs.Content)
	}

	if pools[2].Active || pools[2].Enabled {
		t.Errorf("off = %+v, want inactive and disabled", pools[2])
	}
}

func TestListFailsOnARefusedToken(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	_, err := List(Conn{Host: u.Hostname(), Port: port, APIToken: "u@pve!t=bad"}, "pve-0")
	if err == nil {
		t.Fatal("a refused token listed pools")
	}
}
