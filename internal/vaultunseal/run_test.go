package vaultunseal_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// share returns the nth share of the fake vault. The ones from 6 on are
// another vault's.
func share(n int) string { return strings.Repeat(string(rune('0'+n)), 44) }

// fakeNode is one node, which opens on three different shares of its own.
type fakeNode struct {
	held   []string
	open   bool
	down   bool
	fresh  bool // not initialized
	auto   bool // opens itself
	refuse bool // turns down every share and keeps what it has

	// joins is how many times the node still answers sealed once it has its
	// third share, as one does that has yet to join the others.
	joins   int
	joining bool
}

type fakeVault map[string]*fakeNode

func (v fakeVault) Seal(_ context.Context, addr string) (vaultunseal.Seal, error) {
	n := v[addr]
	if n.down {
		return vaultunseal.Seal{}, vaultunseal.ErrUnreachable
	}

	if n.joining {
		n.joins--
		n.open = n.joins < 0
	}

	s := vaultunseal.Seal{Type: "shamir", Initialized: !n.fresh, Sealed: !n.open, Shares: 5, Threshold: 3, Progress: len(n.held)}
	if n.auto {
		s.Type = "awskms"
	}

	return s, nil
}

func (v fakeVault) Unseal(ctx context.Context, addr string, b []byte) (vaultunseal.Seal, error) {
	n := v[addr]
	if n.down || n.fresh || n.open {
		return vaultunseal.Seal{}, errors.New("a node that cannot take a share was given one")
	}

	if n.refuse {
		return vaultunseal.Seal{}, vaultunseal.ErrRefused
	}

	if !slices.Contains(n.held, string(b)) {
		n.held = append(n.held, string(b))
	}

	if len(n.held) == 3 {
		good := !slices.ContainsFunc(n.held, func(s string) bool { return s[0] > '5' })
		n.held, n.open, n.joining = nil, good && n.joins == 0, good && n.joins > 0

		if !good {
			return vaultunseal.Seal{}, vaultunseal.ErrRefused
		}
	}

	return v.Seal(ctx, addr)
}

// typed answers each question with the next of answers, and then with none.
func typed(answers ...string) (vaultunseal.Ask, *int) {
	asked := 0

	return func(context.Context, string) ([]byte, error) {
		asked++
		if asked > len(answers) {
			return nil, nil
		}

		return []byte(answers[asked-1]), nil
	}, &asked
}

func runFake(t *testing.T, v fakeVault, answers ...string) (string, int, error) {
	t.Helper()

	var out bytes.Buffer

	addrs := []string{"10.0.0.5:443", "10.0.1.5:443", "10.0.2.5:443"}
	ask, asked := typed(answers...)
	_, err := vaultunseal.Run(context.Background(), v, addrs, ask, &out)

	for _, a := range answers {
		if len(a) > 8 {
			assert.NotContains(t, out.String(), a, "the output holds a share")

			if err != nil {
				assert.NotContains(t, err.Error(), a)
			}
		}
	}

	return out.String(), *asked, err
}

func sealedVault() fakeVault {
	return fakeVault{"10.0.0.5:443": {}, "10.0.1.5:443": {}, "10.0.2.5:443": {}}
}

func TestRun_ThreeSharesOpenEveryNode(t *testing.T) {
	t.Parallel()

	v := sealedVault()
	out, asked, err := runFake(t, v, share(1), " "+share(3)+"\r\n", share(5))
	require.NoError(t, err)
	assert.Equal(t, 3, asked)
	assert.Contains(t, out, "10.0.1.5: sealed, with 0 of the 3 keys it needs")
	assert.Contains(t, out, "3 of the 3 nodes are open.")

	for addr, n := range v {
		assert.True(t, n.open, addr)
	}
}

// A node that has yet to join the others takes its last key, answers that it
// is sealed with none, and opens a moment later. It needs no key again.
func TestRun_ANodeThatIsJoiningGetsTimeToOpen(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := sealedVault()
		v["10.0.1.5:443"].joins = 4
		v["10.0.2.5:443"].joins = 6

		out, asked, err := runFake(t, v, share(1), share(2), share(3), share(4))
		require.NoError(t, err)
		assert.Equal(t, 3, asked, "asked for a key again")
		assert.Contains(t, out, "10.0.1.5: it has all 3 keys and is opening")
		assert.Contains(t, out, "3 of the 3 nodes are open.")
	})
}

func TestRun_ANodeThatNeverOpensIsNamed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := sealedVault()
		v["10.0.2.5:443"].joins = 1 << 30

		out, asked, err := runFake(t, v, share(1), share(2), share(3), share(4))
		require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
		assert.Equal(t, 3, asked, "asked for keys that would not help")
		assert.Contains(t, out, "10.0.2.5: it took all 3 keys and has not opened")
	})
}

func TestRun_AnOpenVaultAsksForNothing(t *testing.T) {
	t.Parallel()

	_, asked, err := runFake(t, fakeVault{"10.0.0.5:443": {open: true}, "10.0.1.5:443": {open: true}, "10.0.2.5:443": {open: true}})
	require.NoError(t, err)
	assert.Zero(t, asked)
}

// Nobody has to bring three keys. Each holder gives theirs and leaves.
func TestRun_HoldersTakeTurns(t *testing.T) {
	t.Parallel()

	v := sealedVault()

	out, _, err := runFake(t, v, share(2))
	require.NoError(t, err, "a holder whose key was taken has done their part")
	assert.Contains(t, out, "need up to 2 more keys")

	out, _, err = runFake(t, v, share(4))
	require.NoError(t, err)
	assert.Contains(t, out, "These nodes are still sealed and need 1 more key: 10.0.0.5, 10.0.1.5, 10.0.2.5. ")

	out, asked, err := runFake(t, v, share(1))
	require.NoError(t, err)
	assert.Equal(t, 1, asked)
	assert.Contains(t, out, "3 of the 3 nodes are open.")
}

// The nodes can be at different counts, as after one of them restarted.
func TestRun_NodesAtDifferentCounts(t *testing.T) {
	t.Parallel()

	v := fakeVault{"10.0.0.5:443": {held: []string{share(1), share(2)}}, "10.0.1.5:443": {open: true}, "10.0.2.5:443": {}}

	out, asked, err := runFake(t, v, share(1), share(2), share(3))
	require.NoError(t, err)
	assert.Equal(t, 3, asked)
	assert.Contains(t, out, "10.0.0.5: it already had that key")
	assert.Contains(t, out, "3 of the 3 nodes are open.")
}

func TestRun_AWrongShareStartsTheCountAgain(t *testing.T) {
	t.Parallel()

	v := sealedVault()
	out, asked, err := runFake(t, v, share(1), share(7), share(2), share(1), share(2), share(3))
	require.NoError(t, err)
	assert.Equal(t, 6, asked)
	assert.Contains(t, out, "do not open it together, so it dropped them all")
	assert.Contains(t, out, "3 of the 3 nodes are open.")

	_, _, err = runFake(t, sealedVault(), share(1), share(7), share(2))
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen, "the nodes dropped every key, so nothing was given")
}

func TestRun_ANodeThatRefusesKeepsItsCount(t *testing.T) {
	t.Parallel()

	v := fakeVault{"10.0.0.5:443": {refuse: true, held: []string{share(1), share(2)}}, "10.0.1.5:443": {open: true}, "10.0.2.5:443": {open: true}}

	out, _, err := runFake(t, v, share(3))
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.Contains(t, out, "it refused the key")
	assert.NotContains(t, out, "dropped them all")
}

func TestRun_TextThatIsNoShareReachesNoNode(t *testing.T) {
	t.Parallel()

	v := sealedVault()
	out, _, err := runFake(t, v, "my dog's name is Rex")
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.Contains(t, out, "That is not an unseal key")
	assert.Empty(t, v["10.0.0.5:443"].held)
}

// The nodes that answer are opened, and the run still fails, so nobody
// takes the vault for whole.
func TestRun_NodesThatCannotTakeAShare(t *testing.T) {
	t.Parallel()

	v := fakeVault{"10.0.0.5:443": {}, "10.0.1.5:443": {down: true}, "10.0.2.5:443": {fresh: true}}

	out, _, err := runFake(t, v, share(1), share(2), share(3))
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.True(t, v["10.0.0.5:443"].open)
	assert.Contains(t, out, "1 of the 3 nodes are open")
	assert.Contains(t, out, "10.0.1.5: it does not answer")
	assert.Contains(t, out, "10.0.1.5, 10.0.2.5")

	_, asked, err := runFake(t, fakeVault{"10.0.0.5:443": {down: true}, "10.0.1.5:443": {down: true}, "10.0.2.5:443": {down: true}}, share(1))
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.Zero(t, asked)
}

// The shares of a vault that opens itself are recovery shares.
func TestRun_AVaultThatOpensItself(t *testing.T) {
	t.Parallel()

	v := sealedVault()
	v["10.0.1.5:443"].auto = true

	_, asked, err := runFake(t, v, share(1))
	require.ErrorIs(t, err, vaultunseal.ErrNotShamir)
	assert.Zero(t, asked)
}

func TestRun_StopsWithoutAnAnswer(t *testing.T) {
	t.Parallel()

	noTerminal := errors.New("no terminal")

	for _, tc := range []struct{ asked, want error }{{io.EOF, vaultunseal.ErrNotOpen}, {noTerminal, noTerminal}} {
		_, err := vaultunseal.Run(context.Background(), sealedVault(), []string{"10.0.0.5:443"},
			func(context.Context, string) ([]byte, error) { return nil, tc.asked }, io.Discard)
		require.ErrorIs(t, err, tc.want)
	}
}

// The bytes that a person typed are cleared once the nodes have them.
func TestRun_ClearsTheShare(t *testing.T) {
	t.Parallel()

	b := []byte(share(1))
	first := true

	_, _ = vaultunseal.Run(context.Background(), sealedVault(), []string{"10.0.0.5:443"},
		func(context.Context, string) ([]byte, error) {
			if first {
				first = false

				return b, nil
			}

			return nil, nil
		}, io.Discard)

	assert.Equal(t, make([]byte, len(b)), b)
}
