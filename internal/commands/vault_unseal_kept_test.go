package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// deadNode is an address where nothing answers.
const deadNode = "127.0.0.1:1"

func (h *unsealHost) nodesFile() string {
	return filepath.Join(h.deps.stateHome, "vault", "lab-mgmt", "nodes.json")
}

// keeps writes the host's own list of the vault's nodes.
func (h *unsealHost) keeps(t *testing.T, addrs ...string) {
	t.Helper()

	b, err := json.Marshal(map[string]any{"kit": "openbao", "nodes": addrs, "written": "2026-12-25T19:00:00Z"})
	require.NoError(t, err)
	h.writeNodesFile(t, string(b))
}

func (h *unsealHost) writeNodesFile(t *testing.T, text string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(h.nodesFile()), 0o700))
	require.NoError(t, os.WriteFile(h.nodesFile(), []byte(text), 0o600))
}

// kept is the nodes in the host's own list.
func (h *unsealHost) kept(t *testing.T) []string {
	t.Helper()

	b, err := os.ReadFile(h.nodesFile())
	require.NoError(t, err)

	var got struct {
		Nodes []string `json:"nodes"`
	}

	require.NoError(t, json.Unmarshal(b, &got))

	return got.Nodes
}

// Every node is sealed and the manifest is in the vault, and the host's own
// list names all of the nodes. Each holder gives one key and is done, and the
// last one hears that the vault is open.
func TestVaultUnseal_AFullOutageWithAKeptList(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.keeps(t, addrsOf(nodes, 0, 1, 2)...)

	h.typed = []string{unsealShareA}

	out, err := h.run(t)
	require.NoError(t, err, "the first holder's part is done")
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, "The vault is not open yet.")
	assert.Contains(t, out, "still sealed and need 1 more key: "+nodes[0].addr+", "+nodes[1].addr+", "+nodes[2].addr)

	h.typed = []string{unsealShareB}

	out, err = h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.NotContains(t, out, "not open yet")

	for _, n := range nodes {
		assert.Equal(t, 2, n.given())
	}
}

// The kept list never says by itself that it is whole.
func TestVaultUnseal_AKeptListThatTheRecordCannotConfirm(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.keeps(t, append(addrsOf(nodes, 0, 1, 2), deadNode)...)
	openAll(nodes...)

	h.deps.record = func(context.Context, string, string, string) ([]string, error) { return nil, errors.New("no token") }

	_, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)

	h.keeps(t, addrsOf(nodes, 0, 1)...)

	out, err := h.run(t)
	require.ErrorContains(t, err, "--node")
	assert.NotContains(t, out, everyNodeOpen)
	assert.Equal(t, addrsOf(nodes, 0, 1), h.kept(t))
}

// A deploy that failed added the third node, so the record of the last good
// deploy doesn't name it. It answers as a node of this vault, so it is one.
func TestVaultUnseal_ANodeThatAFailedDeployAdded(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	h.keeps(t, addrsOf(nodes, 0, 1, 2)...)

	record := func(context.Context, string, string, string) ([]string, error) { return addrsOf(nodes, 0, 1), nil }

	// The vault is open from the start, and only the added node is sealed.
	openAll(nodes[0], nodes[1])

	h.deps.record = record

	out, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, nodes[2].addr+": sealed")
	assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))

	h.typed = []string{unsealShareA, unsealShareB}

	out, err = h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.Equal(t, 2, nodes[2].given())
	assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))

	// The vault is sealed at first, and its record comes only at the end.
	h, nodes = outage(t)
	h.keeps(t, addrsOf(nodes, 0, 1, 2)...)
	h.typed = []string{unsealShareA, unsealShareB}
	h.deps.record = func(ctx context.Context, _, _, _ string) ([]string, error) {
		if nodes[0].given() < 2 {
			return nil, errors.New("the bloc's vault is sealed")
		}

		return record(ctx, "", "", "")
	}

	out, err = h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))
}

// An address that this host kept can have passed to somebody else since. What
// answers there is no node of the vault, because the vault's CA didn't sign for
// it, and it gets no key.
func TestVaultUnseal_AKeptAddressThatSomebodyElseHas(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	other := newUnsealNode(t)
	h.keeps(t, append(addrsOf(nodes, 0, 1, 2), other.addr)...)
	h.typed = []string{unsealShareA, unsealShareB}

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, "no longer names "+other.addr)
	assert.Contains(t, out, everyNodeOpen)
	assert.Zero(t, other.given())
	assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))
}

// tookOff starts the sentence about an address that left the kept list.
const tookOff = "This run took "

// Only a run in which every node is open and the record could be read takes an
// address out of the kept list.
func TestVaultUnseal_WhenTheKeptListShrinks(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	all := addrsOf(nodes, 0, 1, 2)
	h.keeps(t, append(addrsOf(nodes, 0, 1), deadNode)...)
	openAll(nodes[0], nodes[1])

	// The third node is still sealed, so the list only grows.
	out, err := h.run(t)
	require.ErrorIs(t, err, vaultunseal.ErrNotOpen)
	assert.NotContains(t, out, everyNodeOpen)
	assert.Contains(t, out, deadNode)
	assert.NotContains(t, out, tookOff)
	assert.ElementsMatch(t, append(all, deadNode), h.kept(t))

	// A run over named nodes takes nothing out either.
	openAll(nodes[2])

	out, err = h.run(t, "--node", nodes[0].addr, "--node", nodes[1].addr, "--node", nodes[2].addr)
	require.NoError(t, err)
	assert.NotContains(t, out, tookOff)
	assert.ElementsMatch(t, append(all, deadNode), h.kept(t))

	out, err = h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.Contains(t, out, "no longer names "+deadNode)
	assert.Contains(t, out, tookOff+deadNode+" off this host's list")
	assert.Contains(t, out, "If a deploy that failed added a node there")
	assert.ElementsMatch(t, all, h.kept(t))

	// It is off the list now, so the next run has nothing to say.
	out, err = h.run(t)
	require.NoError(t, err)
	assert.NotContains(t, out, tookOff)
}

// A bloc from before the list gets one from any run that can read the record.
func TestVaultUnseal_AnOpenVaultLeavesItsNodes(t *testing.T) {
	t.Parallel()

	h, nodes := outage(t)
	openAll(nodes...)

	out, err := h.run(t)
	require.NoError(t, err)
	assert.Contains(t, out, everyNodeOpen)
	assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))

	info, err := os.Stat(h.nodesFile())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// A list that can't be read may have named a node that nothing else names, so
// it is never taken for an empty one.
func TestVaultUnseal_AKeptListThatCannotBeRead(t *testing.T) {
	t.Parallel()

	for name, text := range map[string]string{
		"empty": "", "cut short": `{"kit":"openbao","nodes":["10.0.`, "no nodes": `{"kit":"openbao","nodes":[]}`,
		"not an address": `{"kit":"openbao","nodes":["vault.example"]}`, "another kit": `{"kit":"../x","nodes":["10.0.0.5"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, nodes := outage(t)
			h.writeNodesFile(t, text)
			openAll(nodes...)

			out, err := h.run(t)
			require.ErrorContains(t, err, "--node")
			assert.Contains(t, out, "list that this host keeps")
			assert.NotContains(t, out, everyNodeOpen)

			b, err := os.ReadFile(h.nodesFile())
			require.NoError(t, err)
			assert.Equal(t, text, string(b), "the run replaced a list that it could not read")

			// A person who names every node is who can tell, and the list is
			// then written again.
			out, err = h.run(t, "--node", nodes[0].addr, "--node", nodes[1].addr, "--node", nodes[2].addr)
			require.NoError(t, err)
			assert.Contains(t, out, "Every node that you named is open.")
			assert.Equal(t, addrsOf(nodes, 0, 1, 2), h.kept(t))

			out, err = h.run(t)
			require.NoError(t, err)
			assert.Contains(t, out, everyNodeOpen)
		})
	}

	// A holder who can't be told which nodes there are hears so, even though
	// their key was taken.
	h, _ := outage(t, 0, 1)
	h.writeNodesFile(t, "{")
	h.typed = []string{unsealShareA}

	out, err := h.run(t)
	require.ErrorContains(t, err, "--node")
	assert.Contains(t, out, "The vault is not open yet.")
}

// The bloc's config can be what is broken, and then the list names the kit.
func TestVaultUnseal_TheKeptListNamesTheKit(t *testing.T) {
	t.Parallel()

	h := newUnsealHost(t)
	h.deps.kit = func(string) (string, error) { return "", errors.New("no config") }
	h.deps.nodes = vaultunseal.ManifestNodes
	assert.Equal(t, "openbao", unsealKit(h.deps, "lab"))

	h.writeNodesFile(t, `{"kit":"vault","nodes":["10.0.0.5"]}`)
	assert.Equal(t, "vault", unsealKit(h.deps, "lab"))
}
