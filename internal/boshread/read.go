// Package boshread makes the reads of a BOSH director that only its admin
// client may make. It offers a closed list of kinds, each a fixed set of
// GET requests, and passes on only the fields an Item names, so nothing a
// director answers reaches a caller unless a field here takes it. No kind
// reads a variable's value or a credential, and no kind starts a director
// task.
package boshread

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/fivetwenty-io/boshapi/pkg/boshapi"
	"github.com/fivetwenty-io/boshapi/pkg/boshclient"
)

// Kind names one read in the closed list.
type Kind string

// The reads. A new one widens what the admin client is used for, so it is
// added only with approval.
const (
	OrphanDisks      Kind = "orphan-disks"
	OrphanedVMs      Kind = "orphaned-vms"
	OrphanedNetworks Kind = "orphaned-networks"
	Snapshots        Kind = "snapshots"
	Variables        Kind = "variables"
	Problems         Kind = "problems"
	Resurrection     Kind = "resurrection"
	Cleanup          Kind = "cleanup"
	CleanupAll       Kind = "cleanup-all"
)

// The bounds of one read.
const (
	maxItems    = 2000
	maxField    = 512
	maxResponse = 8 << 20
	perRequest  = 10 * time.Second
	overall     = 20 * time.Second
)

var (
	// ErrKind is returned for a kind outside the list.
	ErrKind = errors.New("there is no such read")
	// ErrRead is returned for a director that refused a read or did not
	// answer it. It carries nothing the director said.
	ErrRead = errors.New("the director did not answer the read")
)

// Login is how a read reaches a director with its admin client.
type Login interface {
	Name() string
	Endpoints() (director, uaa string)
	CAs() string
	Client() (id, secret string)
}

// Item is one thing a read found. Its fields are the whole allowlist.
type Item struct {
	Category    string   `json:"category,omitempty"`
	ID          string   `json:"id,omitempty"`
	CID         string   `json:"cid,omitempty"`
	Name        string   `json:"name,omitempty"`
	Version     string   `json:"version,omitempty"`
	Type        string   `json:"type,omitempty"`
	Description string   `json:"description,omitempty"`
	Size        int64    `json:"size,omitempty"`
	AZ          string   `json:"az,omitempty"`
	Deployment  string   `json:"deployment,omitempty"`
	Instance    string   `json:"instance,omitempty"`
	CreatedAt   string   `json:"createdAt,omitempty"`
	OrphanedAt  string   `json:"orphanedAt,omitempty"`
	Clean       *bool    `json:"clean,omitempty"`
	Paused      *bool    `json:"paused,omitempty"`
	Resolutions []string `json:"resolutions,omitempty"`
}

// Result is one read of one director. Skipped names the deployments that
// could not be asked, so a reader does not take their absence for none.
type Result struct {
	Director  string   `json:"director"`
	Kind      Kind     `json:"kind"`
	Items     []Item   `json:"items"`
	Skipped   []string `json:"skipped"`
	Truncated bool     `json:"truncated"`
}

// reader answers one kind from a director.
type reader func(ctx context.Context, api boshapi.Client, r *Result) error

var readers = map[Kind]reader{
	OrphanDisks:      orphanDisks,
	OrphanedVMs:      orphanedVMs,
	OrphanedNetworks: orphanedNetworks,
	Snapshots:        walk(snapshots),
	Variables:        walk(variables),
	Problems:         walk(problems),
	Resurrection:     resurrection,
	Cleanup:          cleanup(false),
	CleanupAll:       cleanup(true),
}

// Kinds returns the closed list, in order.
func Kinds() []Kind {
	out := make([]Kind, 0, len(readers))
	for k := range readers {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// Read makes the read kind of the director l reaches.
func Read(ctx context.Context, l Login, kind Kind) (Result, error) {
	read, ok := readers[kind]
	if !ok {
		return Result{}, ErrKind
	}

	ctx, cancel := context.WithTimeout(ctx, overall)
	defer cancel()

	url, uaa := l.Endpoints()
	id, secret := l.Client()

	api, err := boshclient.New(ctx, &boshapi.Config{
		DirectorURL:      url,
		ClientID:         id,
		ClientSecret:     secret,
		TokenURL:         uaa + "/oauth/token",
		CACert:           l.CAs(),
		MaxResponseBytes: maxResponse,
		HTTPTimeout:      perRequest,
		UserAgent:        "ocfp",
	})
	if err != nil {
		return Result{}, fmt.Errorf("%w: the client for %s cannot be built", ErrRead, l.Name())
	}

	r := Result{Director: l.Name(), Kind: kind, Items: []Item{}, Skipped: []string{}}

	if err := read(ctx, api, &r); err != nil {
		return Result{}, fmt.Errorf("%w: %s of %s", ErrRead, kind, l.Name())
	}

	return r, nil
}

// add appends an item with its strings bounded, up to maxItems.
func (r *Result) add(i Item) {
	if len(r.Items) >= maxItems {
		r.Truncated = true

		return
	}

	for _, s := range []*string{
		&i.Category, &i.ID, &i.CID, &i.Name, &i.Version, &i.Type, &i.Description,
		&i.AZ, &i.Deployment, &i.Instance, &i.CreatedAt, &i.OrphanedAt,
	} {
		*s = bounded(*s)
	}

	for n := range i.Resolutions {
		i.Resolutions[n] = bounded(i.Resolutions[n])
	}

	r.Items = append(r.Items, i)
}

// bounded cuts s to at most maxField bytes on a rune boundary.
func bounded(s string) string {
	if len(s) <= maxField {
		return s
	}

	n := maxField
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n]
}

// walk asks every deployment in turn, and names in Skipped each that would
// not answer.
func walk(one func(ctx context.Context, api boshapi.Client, deployment string, r *Result) error) reader {
	return func(ctx context.Context, api boshapi.Client, r *Result) error {
		deployments, err := api.Deployments().List(ctx, nil)
		if err != nil {
			return err
		}

		for _, d := range deployments {
			if err := one(ctx, api, d.Name, r); err != nil {
				r.Skipped = append(r.Skipped, bounded(d.Name))
			}
		}

		return nil
	}
}

func orphanDisks(ctx context.Context, api boshapi.Client, r *Result) error {
	disks, err := api.Disks().ListOrphanDisks(ctx)
	for _, d := range disks {
		r.add(Item{
			CID: d.DiskCID, Size: d.Size, AZ: d.AZ, Deployment: d.DeploymentName,
			Instance: d.InstanceName, OrphanedAt: d.OrphanedAt,
		})
	}

	return err
}

func orphanedVMs(ctx context.Context, api boshapi.Client, r *Result) error {
	vms, err := api.OrphanedVMs().List(ctx)
	for _, v := range vms {
		r.add(Item{CID: v.CID, AZ: v.AZ, Deployment: v.DeploymentName, Instance: v.InstanceName, OrphanedAt: v.OrphanedAt})
	}

	return err
}

func orphanedNetworks(ctx context.Context, api boshapi.Client, r *Result) error {
	networks, err := api.Networks().ListOrphaned(ctx)
	for _, n := range networks {
		r.add(Item{Name: n.Name, Type: n.Type, CreatedAt: n.CreatedAt, OrphanedAt: n.OrphanedAt})
	}

	return err
}

func snapshots(ctx context.Context, api boshapi.Client, deployment string, r *Result) error {
	list, err := api.Snapshots().List(ctx, deployment)
	for _, s := range list {
		r.add(Item{
			CID: s.CID, Deployment: deployment, Instance: s.Job + "/" + s.UUID,
			CreatedAt: s.CreatedAt, Clean: &s.Clean,
		})
	}

	return err
}

func variables(ctx context.Context, api boshapi.Client, deployment string, r *Result) error {
	list, err := api.Variables().List(ctx, deployment)
	for _, v := range list {
		r.add(Item{ID: v.ID, Name: v.Name, Deployment: deployment})
	}

	return err
}

func problems(ctx context.Context, api boshapi.Client, deployment string, r *Result) error {
	list, err := api.CloudCheck().ListProblems(ctx, deployment)
	for _, p := range list {
		names := make([]string, 0, len(p.Resolutions))
		for _, res := range p.Resolutions {
			names = append(names, res.Name)
		}

		r.add(Item{
			ID: strconv.Itoa(p.ID), Type: p.Type, Description: p.Description,
			Deployment: deployment, Instance: p.InstanceGroup, Resolutions: names,
		})
	}

	return err
}

func resurrection(ctx context.Context, api boshapi.Client, r *Result) error {
	paused, err := api.Resurrection().Get(ctx)
	if err == nil {
		r.add(Item{Paused: &paused})
	}

	return err
}

// cleanup previews what a cleanup would remove, without removing it.
func cleanup(all bool) reader {
	return func(ctx context.Context, api boshapi.Client, r *Result) error {
		p, err := api.Cleanup().DryRun(ctx, &boshapi.CleanupDryRunOptions{RemoveAll: all})
		if err != nil {
			return err
		}

		for _, rel := range p.Releases {
			for _, v := range rel.Versions {
				r.add(Item{Category: "release", Name: rel.Name, Version: v})
			}
		}

		for _, s := range p.Stemcells {
			r.add(Item{Category: "stemcell", Name: s.Name, Version: s.Version, CID: s.CID})
		}

		for _, c := range p.CompiledPackages {
			r.add(Item{Category: "compiled-package", Name: c.PackageName, Version: c.StemcellOS + "/" + c.StemcellVersion})
		}

		for _, d := range p.OrphanedDisks {
			r.add(Item{Category: "orphaned-disk", CID: d.DiskCID, Size: d.Size})
		}

		for _, v := range p.OrphanedVMs {
			r.add(Item{Category: "orphaned-vm", CID: v.CID})
		}

		return nil
	}
}
