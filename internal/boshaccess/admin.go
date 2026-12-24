package boshaccess

import (
	"context"
	"errors"
	"fmt"
)

// The exodus keys of a director's admin UAA client, the login genesis uses
// for its own operations on the director.
const (
	KeyAdminID     = "admin_username"
	KeyAdminSecret = "admin_password" // #nosec G101 -- an exodus key name, not a hardcoded secret
)

// ErrNoDirector is returned for a name that no kept, built director has.
var ErrNoDirector = errors.New("the bloc has no director of that name")

// ReadAdmin reads how to reach the director name with its admin client,
// from the same exodus Read reads. It asks no other environment. The login
// is for the reads ocfp itself makes, so no command prints it.
func ReadAdmin(ctx context.Context, o Options, name string) (AdminLogin, error) {
	envs, err := directorEnvs(o)
	if err != nil {
		return AdminLogin{}, err
	}

	for _, e := range envs {
		if e.Name != name || (o.Pending != nil && o.Pending(e.Dir, e.Name)) {
			continue
		}

		raw, err := o.Reader.Exodus(ctx, e.Dir, e.Name)
		if err != nil {
			return AdminLogin{}, &UnreadError{Directors: []string{e.Name}}
		}

		d, bad := adminFromExodus(e.Name, raw)
		if len(bad) > 0 {
			return AdminLogin{}, &MissingError{Directors: []DirectorKeys{{Name: e.Name, Keys: bad}}}
		}

		return AdminLogin{director: d}, nil
	}

	return AdminLogin{}, ErrNoDirector
}

// AdminLogin is how ocfp reaches one director with its admin client. It
// formats, logs, and encodes as the director's name alone, and only its
// methods give the values.
type AdminLogin struct {
	director Director
}

// Name is the director's environment.
func (a AdminLogin) Name() string { return a.director.Name }

// Endpoints returns the director's URL and its UAA's URL.
func (a AdminLogin) Endpoints() (string, string) { return a.director.URL, a.director.UAAURL }

// CAs returns the certificates that sign the director's and its UAA's
// certificates, as one PEM bundle.
func (a AdminLogin) CAs() string { return a.director.CACert + "\n" + a.director.UAACACert }

// Client returns the admin client's id and secret.
func (a AdminLogin) Client() (string, string) { return a.director.ClientID, a.director.ClientSecret }

// Format writes the director's name alone, whatever the verb.
func (a AdminLogin) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{director %s}", a.director.Name)
}

func adminFromExodus(name string, raw map[string]any) (Director, []string) {
	return fromKeys(name, raw, KeyAdminID, KeyAdminSecret)
}
