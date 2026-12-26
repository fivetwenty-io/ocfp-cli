package commands

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

const everyNodeOpen = "Every node is open."

// outage is a host whose three nodes are sealed and signed for by the kept CA.
// known are the nodes that a manifest on the host names, and with none there
// is no manifest, as when Genesis keeps its manifests in the vault. The safe
// target names the first node. The vault's own record names all three, and it
// can be read once the first node is open.
func outage(t *testing.T, known ...int) (*unsealHost, []*unsealNode) {
	t.Helper()

	soon := time.Now().Add(time.Hour)
	ca := newSigner(t, soon)

	nodes := make([]*unsealNode, 0, 3)
	for range 3 {
		nodes = append(nodes, newUnsealNode(t, ca.issue(t, soon)))
	}

	h := newUnsealHost(t)
	require.NoError(t, vaultunseal.KeepCA(h.deps.stateHome, "lab-mgmt", ca.pem()))

	h.deps.nodes = func(string, string) ([]string, error) {
		if len(known) == 0 {
			return nil, os.ErrNotExist
		}

		return addrsOf(nodes, known...), nil
	}
	h.deps.targetURL = func(string) (string, error) { return "https://" + nodes[0].addr, nil }
	h.deps.record = func(_ context.Context, bloc, env, kit string) ([]string, error) {
		assert.Equal(t, "lab lab-mgmt openbao", bloc+" "+env+" "+kit)

		if nodes[0].given() < 2 {
			return nil, errors.New("the bloc's vault is sealed")
		}

		return addrsOf(nodes, 0, 1, 2), nil
	}

	return h, nodes
}

func addrsOf(nodes []*unsealNode, which ...int) []string {
	addrs := make([]string, 0, len(which))
	for _, i := range which {
		addrs = append(addrs, nodes[i].addr)
	}

	return addrs
}

func openAll(nodes ...*unsealNode) {
	for _, n := range nodes {
		n.mu.Lock()
		n.shares = map[string]bool{"x": true, "y": true}
		n.mu.Unlock()
	}
}

// Every node is sealed and the manifest is in the vault, so the host knows
// only the safe target's node. Once that one is open the vault says which
// others it has, and the run goes on with them.
func TestVaultUnseal_AFullOutageWithTheManifestInTheVault(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.typed = []string{unsealShareA, unsealShareB, unsealShareA, unsealShareB}

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)

	for _, n := range nodes {
		assert.Equal(t, 2, n.given())
	}
}

// With three nodes, one open node is no vault yet, so the record often can't
// be read. The run then can't tell whether the vault has other nodes.
func TestVaultUnseal_NeverTakesOneNodeForAll(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.typed = []string{unsealShareA, unsealShareB}
	h.deps.record = func(context.Context, string, string, string) ([]string, error) {
		return nil, errors.New("the bloc's vault is sealed")
	}

	for range 2 { // the second run finds the node open and asks for nothing
		out, err := h.run(t)
		require.Error(t, err)
		assert.NotContains(t, out, everyNodeOpen)
		assert.Contains(t, out, "checked only")
		assert.Contains(t, err.Error(), nodes[0].addr)
		assert.Contains(t, err.Error(), "--node")
	}

	assert.Zero(t, nodes[1].given())
}

// A holder who gives one key to the only node that the host knows has left
// the others without it, so that run is no success either.
func TestVaultUnseal_OneKeyForTheOnlyKnownNode(t *testing.T) {
	t.Parallel()

	h, _ := outage(t)
	h.typed = []string{unsealShareA}

	_, err := h.run(t)
	require.ErrorContains(t, err, "--node")

	h, _ = outage(t, 0, 1, 2)
	h.typed = []string{unsealShareA}

	out, err := h.run(t)
	require.NoError(t, err, "the holder's part is done")
	assert.NotContains(t, out, everyNodeOpen)
}

// A manifest from before the last deploy leaves a node out.
func TestVaultUnseal_AStaleListThatLacksANode(t *testing.T) {
	t.Parallel()

	// The vault is sealed at first, and answers once the listed nodes are open.
	h, nodes := outage(t, 0, 1)
	h.typed = []string{unsealShareA, unsealShareB, unsealShareA, unsealShareB}

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.Equal(t, 2, nodes[2].given(), "the node that only the record names")

	// The vault is open from the start, and one node restarted.
	h, nodes = outage(t, 0, 1)
	openAll(nodes[0], nodes[1])

	out, err = h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, nodes[2].addr+": sealed")

	// Without the record, nobody can tell that the list is whole.
	h, nodes = outage(t, 0, 1)
	openAll(nodes...)
	h.deps.record = func(context.Context, string, string, string) ([]string, error) { return nil, errors.New("no token") }

	out, err = h.run(t)
	require.ErrorContains(t, err, "--node")
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, "no token")
}

// A stale list can also name a node that the vault no longer has.
func TestVaultUnseal_AStaleListWithAnOldNode(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.deps.nodes = func(string, string) ([]string, error) {
		return append(addrsOf(nodes, 0, 1, 2), "127.0.0.1:1"), nil
	}
	h.typed = []string{unsealShareA, unsealShareB}

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, "127.0.0.1:1: it does not answer")
	assert.Contains(t, out, "no longer names 127.0.0.1:1")
	assert.NotContains(t, out, tookOff, "only the manifest named it, and never the kept list")
	assert.Contains(t, out, everyNodeOpen)
}

// A node of the vault that doesn't answer is never left out of the count.
func TestVaultUnseal_ANodeThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t, 0, 1)
	openAll(nodes[0], nodes[1])
	h.deps.record = func(context.Context, string, string, string) ([]string, error) {
		return append(addrsOf(nodes, 0, 1), "127.0.0.1:1"), nil
	}

	out, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, "127.0.0.1:1: it does not answer")
	assert.Contains(t, out, "2 of the 3 nodes are open")
}

// Named nodes are the person's own list, and the run says no more than that.
func TestVaultUnseal_NamedNodes(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	openAll(nodes...)

	all := []string{"--node", nodes[0].addr, "--node", nodes[1].addr, "--node", nodes[2].addr}

	out, err := h.run(t, all...)
	require.NoError(t, err)
	assert.Contains(t, out, "Every node that you named is open.")

	// The vault names a node that the person left out.
	out, err = h.run(t, all[:4]...)
	require.ErrorContains(t, err, nodes[2].addr)
	assert.NotContains(t, out, "Every node")

	// A host name can't be compared with the addresses in the record.
	_, port, err := net.SplitHostPort(nodes[0].addr)
	require.NoError(t, err)

	_, err = h.run(t, "--node", "localhost:"+port)
	require.NoError(t, err)

	h.deps.record = func(context.Context, string, string, string) ([]string, error) { return nil, errors.New("no token") }

	out, err = h.run(t, all[:4]...)
	require.NoError(t, err)
	assert.Contains(t, out, "Every node that you named is open.")
	assert.NotContains(t, out, everyNodeOpen)
}

func TestVaultUnseal_WhereTheNodesComeFrom(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	h := newUnsealHost(t)
	h.deps.nodes = vaultunseal.ManifestNodes

	_, err := unsealNodes(ctx, h.deps, "lab", nil)
	require.Error(t, err)

	h.deps.targetURL = func(name string) (string, error) {
		assert.Equal(t, "lab-mgmt", name)

		return "https://10.0.0.5", nil
	}

	got, err := unsealNodes(ctx, h.deps, "lab", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443"}, got.addrs)
	assert.Equal(t, listFromTarget, got.from)

	dir := filepath.Join(h.deps.deployments, "openbao", ".genesis", "manifests")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lab-mgmt.yml"), []byte(
		"instance_groups: [{name: openbao, networks: [{static_ips: [10.0.0.5, 10.0.1.5]}]}]"), 0o600))

	got, err = unsealNodes(ctx, h.deps, "lab", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.5:443", "10.0.1.5:443"}, got.addrs)
	assert.Equal(t, listFromHost, got.from)

	h.deps.record = func(context.Context, string, string, string) ([]string, error) {
		return []string{"10.0.0.5:443", "10.0.1.5:443", "10.0.2.5:443"}, nil
	}

	got, err = unsealNodes(ctx, h.deps, "lab", nil)
	require.NoError(t, err)
	assert.Len(t, got.addrs, 3)
	assert.Equal(t, listFromVault, got.from)

	got, err = unsealNodes(ctx, h.deps, "lab", []string{"10.9.0.5", "10.9.1.5:8200", "fd00::5", "10.9.0.5"})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.9.0.5:443", "10.9.1.5:8200", "[fd00::5]:443"}, got.addrs)
	assert.Equal(t, listFromPerson, got.from)

	_, err = unsealNodes(ctx, h.deps, "lab", []string{"https://10.9.0.5/x"})
	require.Error(t, err)
}

// Genesis writes a list as one string with commas, or as one key for each
// entry, depending on how the kit gave it.
func TestRecordNodes(t *testing.T) {
	t.Parallel()

	want := []string{"10.0.0.5:443", "10.0.1.5:443"}

	for name, data := range map[string]map[string]any{
		"one string": {"ips": "10.0.0.5,10.0.1.5", "url": "https://10.0.0.5"},
		"spaces":     {"ips": "10.0.0.5, 10.0.1.5"},
		"a key each": {"ips[0]": "10.0.0.5", "ips[1]": "10.0.1.5", "ipsum": "x"},
		"a list":     {"ips": []any{"10.0.0.5", "10.0.1.5"}},
	} {
		got, err := recordNodes(data)
		require.NoError(t, err, name)
		assert.Equal(t, want, got, name)
	}

	for name, data := range map[string]map[string]any{
		"none": {"url": "https://10.0.0.5"}, "empty": {"ips": ""}, "no address": {"ips": "10.0.0.5,vault.example"}, "a number": {"ips": 5},
	} {
		_, err := recordNodes(data)
		require.Error(t, err, name)
	}
}

// A vault answers a few seconds after its nodes opened, once they have chosen
// a leader. A run that opened none of them has nothing to wait for.
func TestUnsealList_WaitsForAVaultThatItOpened(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var reads int

		h := newUnsealHost(t)
		h.deps.recordWait = recordWait
		h.deps.record = func(context.Context, string, string, string) ([]string, error) {
			reads++
			if reads < 4 {
				return nil, errors.New("no leader yet")
			}

			return []string{"10.0.0.5:443"}, nil
		}

		got, err := unsealList{}.confirm(context.Background(), h.deps, "lab", false, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, 1, reads)
		require.EqualError(t, got.unread, "no leader yet")

		got, err = unsealList{}.confirm(context.Background(), h.deps, "lab", true, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, []string{"10.0.0.5:443"}, got.record)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		reads = 0
		_, err = unsealList{}.confirm(ctx, h.deps, "lab", true, io.Discard)
		require.ErrorIs(t, err, context.Canceled)
	})
}
