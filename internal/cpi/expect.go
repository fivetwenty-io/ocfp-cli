package cpi

import "context"

// ExpectedGuest is the VM that a caller means by an ID. A provider may find
// another VM under that ID, because an ID can be used again once its VM is
// gone.
type ExpectedGuest struct {
	// Name is the VM's whole name.
	Name string

	// Bloc is the bloc that ocfp made the VM for.
	Bloc string
}

// expectedGuestKey is the ID that the VM is expected under, or empty when it
// is expected under any.
type expectedGuestKey struct{ id string }

// ExpectGuest returns a context that tells a provider which VM the calls made
// with it mean. A provider that finds the VM somewhere else than it was put
// holds it to this before it changes it, and refuses when nothing is said.
func ExpectGuest(ctx context.Context, want ExpectedGuest) context.Context {
	return context.WithValue(ctx, expectedGuestKey{}, want)
}

// GuestExpected is what ExpectGuest put in ctx. The second result is false
// when nothing did, or when a part is missing.
func GuestExpected(ctx context.Context) (ExpectedGuest, bool) {
	want, ok := ctx.Value(expectedGuestKey{}).(ExpectedGuest)

	return want, ok && want.Name != "" && want.Bloc != ""
}

// ExpectGuestByID is ExpectGuest for the VM with one ID. A call about two VMs
// needs it, since each of them has a name of its own.
func ExpectGuestByID(ctx context.Context, id string, want ExpectedGuest) context.Context {
	return context.WithValue(ctx, expectedGuestKey{id: id}, want)
}

// GuestExpectedByID is what ExpectGuestByID put in ctx for id, and what
// GuestExpected gives when it put nothing there.
func GuestExpectedByID(ctx context.Context, id string) (ExpectedGuest, bool) {
	if want, ok := ctx.Value(expectedGuestKey{id: id}).(ExpectedGuest); ok {
		return want, want.Name != "" && want.Bloc != ""
	}

	return GuestExpected(ctx)
}
