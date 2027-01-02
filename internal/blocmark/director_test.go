package blocmark_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// The BOSH CPI tags its VMs with the director and the deployment, and no bloc.
func TestClaimByDirector(t *testing.T) {
	t.Parallel()

	rule, err := blocmark.New("lab", []string{"lab", "lab-two"}, []*cpi.Instance{
		guest("x", "director--lab-red-ocf-bosh"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	template := guest("lab-stemcell", "bloc--lab", "director--lab-mgmt-bosh")
	template.Template = true

	for name, tc := range map[string]struct {
		guest                *cpi.Instance
		want                 blocmark.Claim
		conflicted, stranded bool
	}{
		"its mgmt director":     {guest: guest("vm-1", "director--lab-mgmt-bosh", "deployment--lab-ocf-bosh"), want: blocmark.ByTag},
		"its ocf director":      {guest: guest("vm-2", "director--LAB-ocf-bosh", "deployment--cf"), want: blocmark.ByTag},
		"a service instance":    {guest: guest("vm-3", "director--lab-ocf-bosh", "deployment--redis-6f1a"), want: blocmark.ByTag},
		"its mgmt director VM":  {guest: guest("vm-4", "director--bosh-init", "deployment--lab-mgmt-bosh"), want: blocmark.ByTag},
		"another create-env VM": {guest: guest("lab-jump", "director--bosh-init", "deployment--jump"), want: blocmark.ByName},
		"bosh-init alone":       {guest: guest("lab-jump", "director--bosh-init"), want: blocmark.ByName},
		"a deployment alone":    {guest: guest("vm-5", "deployment--lab-mgmt-bosh"), want: blocmark.NotOurs},
		"another's director":    {guest: guest("lab-x", "director--lab-two-mgmt-bosh"), want: blocmark.NotOurs},
		"an unknown director":   {guest: guest("lab-x", "director--somewhere"), want: blocmark.NotOurs},
		"another's director VM": {guest: guest("lab-x", "director--bosh-init", "deployment--lab-two-mgmt-bosh"), want: blocmark.NotOurs},
		"another's deployment":  {guest: guest("lab-x", "deployment--lab-two-ocf-cf"), want: blocmark.NotOurs},
		"run by ours for another": {
			guest: guest("vm-6", "director--lab-mgmt-bosh", "deployment--lab-two-ocf-bosh"),
			want:  blocmark.NotOurs, conflicted: true, stranded: true,
		},
		"run by ours, marked another's": {
			guest: guest("vm-7", "director--lab-ocf-bosh", "bloc--lab-two"),
			want:  blocmark.NotOurs, conflicted: true, stranded: true,
		},
		"known only by its director": {
			guest: guest("vm-8", "director--lab-mgmt-bosh", "deployment--lab-red-ocf-bosh"),
			want:  blocmark.NotOurs, conflicted: true, stranded: true,
		},
		"our mark, another's director": {
			guest: guest("vm-9", "bloc--lab", "director--lab-two-mgmt-bosh"),
			want:  blocmark.NotOurs, conflicted: true,
		},
		"two directors": {
			guest: guest("vm-10", "director--lab-mgmt-bosh", "director--lab-two-mgmt-bosh"),
			want:  blocmark.NotOurs, conflicted: true, stranded: true,
		},
		"two deployments": {
			guest: guest("vm-11", "director--lab-mgmt-bosh", "deployment--a", "deployment--b"),
			want:  blocmark.NotOurs, conflicted: true,
		},
		"a parker":   {guest: guest("lab-parker-1", "bosh-parker", "bloc--lab", "director--lab-mgmt-bosh"), want: blocmark.NotOurs},
		"a template": {guest: template, want: blocmark.NotOurs},
	} {
		if got := rule.Claim(tc.guest); got != tc.want {
			t.Errorf("%s: Claim = %v, want %v", name, got, tc.want)
		}

		if got := rule.Conflicted(tc.guest); got != tc.conflicted {
			t.Errorf("%s: Conflicted = %v, want %v", name, got, tc.conflicted)
		}

		if got := rule.Stranded(tc.guest); got != tc.stranded {
			t.Errorf("%s: Stranded = %v, want %v", name, got, tc.stranded)
		}
	}
}

// The CPI writes "-" for every byte outside letters, digits, and "-".
func TestClaimByDirectorCleansAsTheCPIDoes(t *testing.T) {
	t.Parallel()

	rule, err := blocmark.New("lab_east", nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := rule.Claim(guest("vm", "director--lab-east-mgmt-bosh")); got != blocmark.ByTag {
		t.Errorf("Claim = %v, want ByTag", got)
	}

	for _, other := range []string{"lab-east", "lab.east"} {
		if _, err := blocmark.New("lab_east", []string{other}, nil); !errors.Is(err, blocmark.ErrSameMark) {
			t.Errorf("%s: err = %v, want ErrSameMark", other, err)
		}
	}
}

// A parker carries its director's UUID, which the director's VMs carry as
// their owner.
func TestParkers(t *testing.T) {
	t.Parallel()

	cluster := []*cpi.Instance{
		guest("vm", "director--lab-mgmt-bosh", "bosh-owner--1a2b"),
		guest("bosh-parker-90000", "bosh-parker", "director--1a2b"),
		guest("bosh-parker-90001", "bosh-parker", "director--9f9f"),
		guest("bosh-parker-90002", "bosh-parker"),
		guest("other", "director--lab-two-mgmt-bosh", "bosh-owner--9f9f"),
	}

	rule, err := blocmark.New("lab", []string{"lab-two"}, cluster)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var names []string
	for _, parker := range rule.Parkers(cluster) {
		names = append(names, parker.Name)
	}

	if !slices.Equal(names, []string{"bosh-parker-90000"}) {
		t.Errorf("Parkers = %v, want only bosh-parker-90000", names)
	}
}
