package boshaccess

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/fivetwenty-io/boshapi/pkg/boshapi"
	"github.com/fivetwenty-io/boshapi/pkg/boshclient"
)

// The bounds of one read of a director's /info.
const (
	infoTime  = 5 * time.Second
	infoBytes = 64 << 10
)

// directorUUID is the form of a director's UUID.
var directorUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// DirectorUUID is a director and the UUID it gives itself, in lower case.
// The CPI writes that UUID on each VM the director makes.
type DirectorUUID struct {
	Name string
	UUID string
}

// ReadUUIDs asks each director that o keeps for its UUID. The address and
// the CA come from the director's exodus, and the ask carries no login,
// because a director answers /info to anyone.
//
// One director that fails doesn't fail the others. The second result names
// each director whose UUID is not known, in name order, which includes one
// that o.Pending names, since a director may own VMs while it is built.
func ReadUUIDs(ctx context.Context, o Options) ([]DirectorUUID, []string, error) {
	envs, err := directorEnvs(o)
	if err != nil {
		return nil, nil, err
	}

	var (
		found  []DirectorUUID
		unread []string
	)

	for _, e := range envs {
		uuid := ""

		if o.Pending == nil || !o.Pending(e.Dir, e.Name) {
			raw, err := o.Reader.Exodus(ctx, e.Dir, e.Name)
			if err == nil {
				uuid = askUUID(ctx, raw)
			}
		}

		if uuid == "" {
			unread = append(unread, e.Name)

			continue
		}

		found = append(found, DirectorUUID{Name: e.Name, UUID: uuid})
	}

	return found, unread, nil
}

// askUUID returns the UUID of the director whose exodus is raw, or nothing
// when it can't be read.
func askUUID(ctx context.Context, raw map[string]any) string {
	address, _ := raw[KeyURL].(string)
	ca, _ := raw[KeyCACert].(string)

	if !httpsURL(address) || !certificates(ca) {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, infoTime)
	defer cancel()

	api, err := boshclient.New(ctx, &boshapi.Config{
		DirectorURL: address, CACert: ca, MaxResponseBytes: infoBytes, HTTPTimeout: infoTime, UserAgent: "ocfp",
	})
	if err != nil {
		return ""
	}

	info, err := api.GetInfo(ctx)
	if err != nil || info == nil {
		return ""
	}

	uuid := strings.ToLower(info.UUID)
	if !directorUUID.MatchString(uuid) {
		return ""
	}

	return uuid
}
