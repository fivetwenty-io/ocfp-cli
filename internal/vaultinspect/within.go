package vaultinspect

import (
	"context"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// within reads through a Reader for no longer than its context lasts. The
// vault client takes no context, so a read that outlasts it is left to
// finish on its own, and its answer is dropped.
type within struct {
	ctx context.Context //nolint:containedctx // it bounds the reads of one call and goes no further
	r   Reader
}

func (w within) GetAll(path string) (map[string]any, error) {
	return ask(w.ctx, func() (map[string]any, error) { return w.r.GetAll(path) })
}

func (w within) List(path string) ([]string, error) {
	return ask(w.ctx, func() ([]string, error) { return w.r.List(path) })
}

func (w within) Version(path string) (vault.SecretVersion, error) {
	return ask(w.ctx, func() (vault.SecretVersion, error) { return w.r.Version(path) })
}

// ask returns what read answers, or the context's error once it ends.
func ask[T any](ctx context.Context, read func() (T, error)) (T, error) {
	type answer struct {
		got T
		err error
	}

	var none T

	if ctx.Err() != nil {
		return none, ctx.Err()
	}

	done := make(chan answer, 1)

	go func() {
		got, err := read()
		done <- answer{got, err}
	}()

	select {
	case a := <-done:
		return a.got, a.err
	case <-ctx.Done():
		return none, ctx.Err()
	}
}
