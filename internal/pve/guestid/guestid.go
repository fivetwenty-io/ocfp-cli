// Package guestid reads what marks a guest on Proxmox VE as one of a
// bloc's own: the UUIDs of the bloc's directors, the create-env state of
// its management director, and the network cards of this host. It also
// opens the bloc's Proxmox VE. It only reads.
package guestid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// maxStateBytes is the most bytes of a create-env state that is read.
const maxStateBytes = 1 << 20

var (
	// ErrNoState is an environment whose repository holds no create-env
	// state.
	ErrNoState = errors.New("the environment has no create-env state on this host")

	// ErrStateUnread is a create-env state that can't be read, or that
	// gives no director ID.
	ErrStateUnread = errors.New("the environment's create-env state can't be read")
)

// Login is the name that leftover.Dial logs in with, as Proxmox VE writes
// it. It is the token's, or the user's when the config holds no whole token.
func Login(cfg *config.Config) string {
	switch {
	case cfg.AuthToken != "" && cfg.TokenSecret != "":
		return cfg.AuthToken
	case cfg.Username != "" && !strings.Contains(cfg.Username, "@"):
		return cfg.Username + "@pam"
	default:
		return cfg.Username
	}
}

// Read reads what marks a guest as bloc's from the repositories under
// root. A deployed director gives its own UUID. The director of the mgmt
// env is made by create-env, which marks that one VM with the ID in its
// state file. The caller adds the addresses of HostMACs.
func Read(ctx context.Context, bloc, root string, r boshinventory.ExodusReader,
	pending func(dir, env string) bool,
) (guests.Identity, error) {
	found, unread, err := boshaccess.ReadUUIDs(ctx, boshaccess.Options{
		DeploymentsDir: root, Reader: r, Pending: pending,
		Keep: func(env string) bool { return blocenv.Owns(bloc, env) },
	})
	if err != nil {
		return guests.Identity{}, fmt.Errorf("read the bloc's directors: %w", err)
	}

	id := guests.Identity{Bloc: bloc, Unread: unread}
	for _, d := range found {
		id.Directors = append(id.Directors, guests.Director{Name: d.Name, UUID: d.UUID})
	}

	mgmt := bloc + blocenv.MgmtSuffix

	envs, err := boshinventory.DirectorEnvs(root, func(env string) bool { return env == mgmt })
	if err != nil {
		return guests.Identity{}, fmt.Errorf("list the bloc's directors: %w", err)
	}

	for _, e := range envs {
		if st, err := State(e.Dir, e.Name); err == nil {
			id.CreateEnv = append(id.CreateEnv, guests.Director{Name: e.Name, UUID: st.DirectorID})
		} else if !slices.Contains(id.Unread, e.Name) {
			id.Unread = append(id.Unread, e.Name)
		}
	}

	slices.Sort(id.Unread)

	return id, nil
}

// State is the create-env state that Genesis keeps for env in the
// repository at dir. It fails with ErrNoState when there is none, and with
// ErrStateUnread when what is there gives no director ID.
func State(dir, env string) (leftover.Identity, error) {
	failure := ErrNoState

	for _, ext := range []string{".json", ".yml"} {
		f, err := os.OpenInRoot(dir, filepath.Join(".genesis", "manifests", env+"-state"+ext))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				failure = ErrStateUnread
			}

			continue
		}

		raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes))
		_ = f.Close()

		if err == nil {
			if st, err := leftover.ParseState(raw); err == nil && st.DirectorID != "" {
				return st, nil
			}
		}

		failure = ErrStateUnread
	}

	return leftover.Identity{}, failure
}

// HostMACs are the addresses of this host's network cards, in lower case.
func HostMACs() []string {
	cards, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var out []string

	for _, c := range cards {
		if len(c.HardwareAddr) > 0 {
			out = append(out, c.HardwareAddr.String())
		}
	}

	return out
}
