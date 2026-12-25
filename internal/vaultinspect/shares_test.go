package vaultinspect

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

const handoff = "secret/lab/mgmt/openbao/vault/seal/handoff"

func openbao(string) (string, error) { return "openbao", nil }

// sealedFixture is a share sealed to a holder made for the test, with the
// holder's fingerprint.
func sealedFixture(t *testing.T) (string, string) {
	t.Helper()

	check := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	e, err := openpgp.NewEntity("Holder", "", "holder@example.test", nil)
	check(err)

	var buf bytes.Buffer

	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	check(err)
	check(e.Serialize(w))
	check(w.Close())

	h, err := vault.ReadHolder(buf.Bytes())
	check(err)

	sealed, err := h.Seal([]byte(sentinel))
	check(err)

	return sealed, h.Fingerprint
}

// handedOff is the record of three sealed shares, as the migration's last
// step writes it.
func handedOff(sealed, fingerprint string) map[string]any {
	d := map[string]any{"threshold": "2", "shares": "3", "handed_off_at": "2026-12-20T00:00:00Z"}

	for i := 1; i <= 3; i++ {
		n := strconv.Itoa(i)
		d["share"+n], d["holder"+n], d["fingerprint"+n] = sealed, "Holder "+n+" <holder"+n+"@example.test>", fingerprint
	}

	return d
}

func TestSharesGivesEachHoldersSealedShare(t *testing.T) {
	t.Parallel()

	sealed, fp := sealedFixture(t)
	v := &fakeVault{data: map[string]map[string]any{
		handoff: handedOff(sealed, fp),
		"secret/lab/mgmt/openbao/vault/seal/keys": {"key1": sentinel, "key2": sentinel, "key3": sentinel},
	}}

	got, err := Shares(context.Background(), v, "lab", now, openbao)
	if err != nil {
		t.Fatal(err)
	}

	want := SharesReport{
		ReadAt: "2026-12-24T00:00:00Z", Bloc: "lab", Env: "lab-mgmt", Kit: "openbao", Threshold: 2, HandedOffAt: "2026-12-20T00:00:00Z",
		Shares: []SealedShare{
			{Number: 1, Holder: "Holder 1 <holder1@example.test>", Fingerprint: fp, Share: sealed},
			{Number: 2, Holder: "Holder 2 <holder2@example.test>", Fingerprint: fp, Share: sealed},
			{Number: 3, Holder: "Holder 3 <holder3@example.test>", Fingerprint: fp, Share: sealed},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("shares = %+v\nwant %+v", got, want)
	}

	// The plain keys sit beside the record, and nothing asks for them.
	if !slices.Equal(v.asked, []string{handoff}) {
		t.Errorf("the vault was asked for %q, want the record alone", v.asked)
	}

	assertNoValue(t, got)
}

// The record is under the kit that the bloc's config names.
func TestSharesReadsUnderTheBlocsKit(t *testing.T) {
	t.Parallel()

	sealed, fp := sealedFixture(t)
	at := "secret/ocfp/lab/east/mgmt/vault/vault/seal/handoff"
	v := &fakeVault{data: map[string]map[string]any{at: handedOff(sealed, fp)}}

	got, err := Shares(context.Background(), v, "ocfp-lab-east", now, func(string) (string, error) { return "vault", nil })
	if err != nil || got.Kit != "vault" || got.Env != "ocfp-lab-east-mgmt" || len(got.Shares) != 3 {
		t.Errorf("shares = %+v, %v", got, err)
	}
}

// A record with anything out of place gives nothing at all, because what
// is out of place could be a plain share.
func TestSharesRefusesARecordOutOfForm(t *testing.T) {
	t.Parallel()

	sealed, fp := sealedFixture(t)

	for name, change := range map[string]func(map[string]any){
		"a plain share":             func(d map[string]any) { d["share2"] = sentinel },
		"a plain share in base64":   func(d map[string]any) { d["share2"] = base64.StdEncoding.EncodeToString([]byte(sentinel)) },
		"a missing share":           func(d map[string]any) { delete(d, "share2") },
		"a share that is no text":   func(d map[string]any) { d["share2"] = 7 },
		"a share more than counted": func(d map[string]any) { d["share4"] = sealed },
		"no count":                  func(d map[string]any) { delete(d, "shares") },
		"a count of none":           func(d map[string]any) { d["shares"] = "0" },
		"a count past the bound":    func(d map[string]any) { d["shares"] = "256" },
		"a count that is no number": func(d map[string]any) { d["shares"] = sentinel },
		"no threshold":              func(d map[string]any) { delete(d, "threshold") },
		"a threshold of none":       func(d map[string]any) { d["threshold"] = "0" },
		"a threshold too high":      func(d map[string]any) { d["threshold"] = "4" },
		"a fingerprint out of form": func(d map[string]any) { d["fingerprint1"] = sentinel },
		"a time out of form":        func(d map[string]any) { d["handed_off_at"] = sentinel },
	} {
		d := maps.Clone(handedOff(sealed, fp))
		change(d)

		got, err := Shares(context.Background(), &fakeVault{data: map[string]map[string]any{handoff: d}}, "lab", now, openbao)
		if !reflect.DeepEqual(got, SharesReport{}) {
			t.Errorf("%s: a report came back with the refusal", name)
		}

		var coded *Error
		if !errors.As(err, &coded) || *coded != (Error{Code: CodeSharesInvalid, Path: handoff}) {
			t.Errorf("%s: %v, want %s at the record alone", name, err, CodeSharesInvalid)
		}
	}
}

// A key can carry any name, so the name is cut to printable text and never
// keeps a holder's share back.
func TestSharesCleansAHoldersName(t *testing.T) {
	t.Parallel()

	sealed, fp := sealedFixture(t)
	d := handedOff(sealed, fp)
	d["holder1"], d["holder2"] = "Two\nlines\x1b", strings.Repeat("h", maxText+1)
	delete(d, "holder3")

	got, err := Shares(context.Background(), &fakeVault{data: map[string]map[string]any{handoff: d}}, "lab", now, openbao)
	if err != nil {
		t.Fatal(err)
	}

	if a, b, c := got.Shares[0].Holder, got.Shares[1].Holder, got.Shares[2].Holder; a != "Twolines" || len(b) != maxText || c != "" {
		t.Errorf("the holders are %q, %q, and %q", a, b, c)
	}
}

func TestSharesFailuresAreCoded(t *testing.T) {
	t.Parallel()

	deleted := map[string]map[string]any{handoff: {"data": nil, "metadata": map[string]any{"version": json.Number("2")}}}

	for name, c := range map[string]struct {
		v    *fakeVault
		kit  func(string) (string, error)
		want Error
	}{
		"never handed off": {&fakeVault{}, openbao, Error{Code: CodeSharesNone, Path: handoff}},
		"deleted":          {&fakeVault{data: deleted}, openbao, Error{Code: CodeSharesNone, Path: handoff}},
		"denied":           {&fakeVault{fail: map[string]error{handoff: denied()}}, openbao, Error{Code: CodeDenied, Path: handoff}},
		"sealed":           {&fakeVault{fail: map[string]error{handoff: sealed()}}, openbao, Error{Code: CodeSealed, Path: handoff}},
		"offline":          {&fakeVault{fail: map[string]error{handoff: offline()}}, openbao, Error{Code: CodeUnreachable, Path: handoff}},
		"no config":        {&fakeVault{}, func(string) (string, error) { return "", errors.New(sentinel) }, Error{Code: CodeConfigUnread}},
	} {
		_, err := Shares(context.Background(), c.v, "lab", now, c.kit)

		var coded *Error
		if !errors.As(err, &coded) || *coded != c.want {
			t.Errorf("%s: %v, want %v", name, err, &c.want)
		}
	}
}

func TestSharesStopsWithItsContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()

	<-ctx.Done()

	_, err := Shares(ctx, &fakeVault{}, "lab", now, openbao)

	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeUnreachable {
		t.Errorf("shares = %v, want %s", fmt.Sprint(err), CodeUnreachable)
	}
}
