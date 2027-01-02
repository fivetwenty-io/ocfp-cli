// Package pvepool reads the storage pools of a Proxmox VE node and picks
// the pool that a BOSH director's CPI uploads stemcells to.
//
// The CPI uploads each stemcell as a qcow2 file with the "import" content
// type before it builds the template on vm_storage. A block pool, such as
// LVM, LVM-thin, ZFS, or RBD, cannot hold that file, so stemcell_storage
// has to name a file pool whose content allows import.
package pvepool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"

	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/clusterstorage"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/api/nodes"
	pve "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
)

// stemcellContent is the content type the CPI uploads stemcells as.
const stemcellContent = "import"

// listTimeout bounds one read of a node's pools.
const listTimeout = 20 * time.Second

// blockTypes are the pool types that hold only block volumes, which the
// CPI refuses as stemcell storage whatever their content says.
var blockTypes = map[string]bool{
	"lvm": true, "lvmthin": true, "zfspool": true, "zfs": true,
	"rbd": true, "iscsi": true, "iscsidirect": true,
}

var (
	// ErrList is a read of the node's pools that failed.
	ErrList = errors.New("the node's storage pools cannot be read")

	// ErrUnfitOverride is a pool the bloc config names that the node
	// lacks, or that cannot hold a stemcell.
	ErrUnfitOverride = errors.New("the pool the bloc config names cannot hold a stemcell")

	// ErrNoStemcellPool is a node with no pool that can hold a stemcell.
	ErrNoStemcellPool = errors.New("the node has no pool that can hold a stemcell")
)

// Pool is one storage pool as a node sees it.
type Pool struct {
	Name    string
	Type    string
	Content []string
	Shared  bool
	Active  bool
	Enabled bool

	// ReadOnly is a share whose mount options hold "ro". A share that its
	// server exports read-only is not marked, because the API cannot tell.
	ReadOnly bool

	// Clustered is set on every pool of a node that is one of several,
	// where a pool that is not shared is out of the other nodes' reach.
	Clustered bool

	// Avail is the pool's free space in bytes.
	Avail int64
}

// HoldsStemcells reports whether the CPI can upload a stemcell to p: an
// enabled, active file pool whose content allows import.
func (p Pool) HoldsStemcells() bool {
	return p.Enabled && p.Active && !blockTypes[strings.ToLower(p.Type)] && slices.Contains(p.Content, stemcellContent)
}

// Conn is how to reach a node's Proxmox VE API. It holds credentials, so
// it is never printed; Redacted is the form that can be.
type Conn struct {
	Host      string
	Port      int
	VerifySSL bool

	// CAFile is the CA file to verify the certificate with in place of the
	// system's roots. It counts only with VerifySSL.
	CAFile string

	// APIToken is the token as user@realm!name=secret. Username and
	// Password are used when it is empty.
	APIToken string
	Username string
	Password string
}

// Redacted is c without its credentials.
func (c Conn) Redacted() Conn {
	return Conn{Host: c.Host, Port: c.Port, VerifySSL: c.VerifySSL, CAFile: c.CAFile}
}

// ConnFromCPI builds the Conn for host and port from the credentials in
// data, the keys `ocfp vault populate` writes to a bloc's cpi/pve path:
// api_token, or token_id and token_secret, or username and password. It
// returns false when data holds none of them.
func ConnFromCPI(data map[string]any, host string, port int, verify bool) (Conn, bool) {
	c := Conn{Host: host, Port: port, VerifySSL: verify}

	str := func(k string) string {
		s, _ := data[k].(string)

		return strings.TrimSpace(s)
	}

	switch {
	case str("api_token") != "":
		c.APIToken = str("api_token")
	case str("token_id") != "" && str("token_secret") != "":
		c.APIToken = str("token_id") + "=" + str("token_secret")
	case str("username") != "" && str("password") != "":
		c.Username, c.Password = str("username"), str("password")
	default:
		return Conn{}, false
	}

	return c, true
}

// Lister lists the pools of node through c.
type Lister func(c Conn, node string) ([]Pool, error)

// StemcellPool returns the pool the CPI should upload stemcells to on
// node. A pool the bloc config names in override is used when the node
// has it and it can hold stemcells, and is ErrUnfitOverride otherwise.
// With no override, the pool vault names in current is kept when it can
// hold stemcells and is not mounted read-only. Otherwise the pick is a
// writable pool that can: on a single node a local one before a shared
// one, and on a cluster a shared one before a local one, then the one
// with the most free space. So a vault that names a block pool, as one
// written before the CPI split staging from the template, gets a file
// pool in its place.
func StemcellPool(list Lister, c Conn, node, override, current string) (string, error) {
	p, err := Pick(list, c, node, override, current)

	return p.Name, err
}

// Pick is StemcellPool, giving the whole pool.
func Pick(list Lister, c Conn, node, override, current string) (Pool, error) {
	pools, err := list(c, node)
	if err != nil {
		return Pool{}, fmt.Errorf("%w: %w", ErrList, err)
	}

	named := func(name string) (Pool, bool) {
		i := slices.IndexFunc(pools, func(p Pool) bool { return p.Name == name })
		if i < 0 || !pools[i].HoldsStemcells() {
			return Pool{}, false
		}

		return pools[i], true
	}

	if override != "" {
		if p, ok := named(override); ok {
			return p, nil
		}

		return Pool{}, ErrUnfitOverride
	}

	if p, ok := named(current); ok && !p.ReadOnly {
		return p, nil
	}

	var best *Pool

	for i := range pools {
		p := &pools[i]
		if !p.HoldsStemcells() || p.ReadOnly {
			continue
		}

		if best == nil || better(*p, *best) {
			best = p
		}
	}

	if best == nil {
		return Pool{}, ErrNoStemcellPool
	}

	return *best, nil
}

// CanUpload reports whether node's pool name can take a stemcell upload:
// it can hold stemcells and is not mounted read-only.
func CanUpload(list Lister, c Conn, node, name string) (bool, error) {
	pools, err := list(c, node)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrList, err)
	}

	return slices.ContainsFunc(pools, func(p Pool) bool {
		return p.Name == name && p.HoldsStemcells() && !p.ReadOnly
	}), nil
}

// better reports whether a is a better stemcell pool than b. On a single
// node local comes first, since a share may refuse writes without saying
// so, and on a cluster shared comes first, since every node can read it.
// Then more free space wins, then the name for a steady pick.
func better(a, b Pool) bool {
	if a.Shared != b.Shared {
		return a.Shared == a.Clustered
	}

	if a.Avail != b.Avail {
		return a.Avail > b.Avail
	}

	return cmp.Less(a.Name, b.Name)
}

// Dial returns a client of the Proxmox VE API that c names. It holds c's
// credentials, and it bounds each read it makes.
func Dial(c Conn) (pve.Client, error) { //nolint:ireturn // the client library gives an interface
	opts := pve.Options{Host: c.Host, Port: c.Port, Protocol: "https", Timeout: listTimeout}

	if c.APIToken != "" {
		opts.APIToken, opts.APITokenName = c.APIToken, "PVEAPIToken"
	} else {
		opts.Username, opts.Password, opts.AutoLogin = c.Username, c.Password, true
	}

	ca := cafile.Path(c.VerifySSL, c.CAFile)

	err := cafile.Check(ca)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error names the setting and the file
	}

	switch {
	case !c.VerifySSL:
		opts.SSLOptions = &pve.SSLOptions{VerifyMode: pve.SSLVerifyNone}
	case ca != "":
		opts.SSLOptions = &pve.SSLOptions{VerifyMode: pve.SSLVerifyFull, VerifyHostname: true, CACert: ca}
	}

	client, err := pve.NewClient(opts)
	if err != nil {
		return nil, fmt.Errorf("reach the Proxmox VE API: %w", err)
	}

	return client, nil
}

// List lists the pools of node through c's Proxmox VE API.
func List(c Conn, node string) ([]Pool, error) {
	client, err := Dial(c)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()

	resp, err := nodes.New(client).ListStorage(ctx, node, nil)
	if err != nil {
		return nil, fmt.Errorf("list the storage of node %s: %w", node, err)
	}

	readOnly, err := readOnlyShares(ctx, client)
	if err != nil {
		return nil, err
	}

	members, err := nodes.New(client).ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the cluster's nodes: %w", err)
	}

	clustered := len(*members) > 1
	pools := make([]Pool, 0, len(*resp))

	for _, raw := range *resp {
		var s struct {
			Storage string      `json:"storage"`
			Type    string      `json:"type"`
			Content string      `json:"content"`
			Shared  json.Number `json:"shared"`
			Active  json.Number `json:"active"`
			Enabled json.Number `json:"enabled"`
			Avail   json.Number `json:"avail"`
		}

		err := json.Unmarshal(raw, &s)
		if err != nil {
			return nil, fmt.Errorf("read a storage pool of node %s: %w", node, err)
		}

		avail, _ := s.Avail.Int64()

		pools = append(pools, Pool{
			Name: s.Storage, Type: s.Type, Content: splitContent(s.Content),
			Shared: flag(s.Shared), Active: flag(s.Active), Enabled: flag(s.Enabled), Avail: avail,
			ReadOnly: readOnly[s.Storage], Clustered: clustered,
		})
	}

	return pools, nil
}

// readOnlyShares returns the names of the pools whose configured mount
// options make them read-only. The node's storage listing carries no
// options, so they come from the cluster's storage configuration.
func readOnlyShares(ctx context.Context, client pve.Client) (map[string]bool, error) {
	resp, err := clusterstorage.New(client).ListStorage(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list the storage configuration: %w", err)
	}

	out := map[string]bool{}

	for _, raw := range *resp {
		var s struct {
			Storage string `json:"storage"`
			Options string `json:"options"`
		}

		err := json.Unmarshal(raw, &s)
		if err != nil {
			return nil, fmt.Errorf("read a storage configuration: %w", err)
		}

		out[s.Storage] = mountsReadOnly(s.Options)
	}

	return out, nil
}

// mountsReadOnly reports whether the mount options end up read-only, as
// the last of "ro" and "rw" decides.
func mountsReadOnly(options string) bool {
	readOnly := false

	for _, o := range strings.Split(options, ",") {
		switch strings.TrimSpace(o) {
		case "ro":
			readOnly = true
		case "rw":
			readOnly = false
		}
	}

	return readOnly
}

// flag reads one of the API's 0 or 1 numbers.
func flag(n json.Number) bool {
	v, err := n.Int64()

	return err == nil && v != 0
}

// splitContent splits the API's content list, which it gives as one
// string with commas between the types.
func splitContent(s string) []string {
	var out []string

	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}

	return out
}
