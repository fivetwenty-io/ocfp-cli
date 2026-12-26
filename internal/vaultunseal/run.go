package vaultunseal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// These are why a run ended with a node that is not open.
var (
	// ErrNotOpen is returned when nodes are left that a further share would
	// not open, or that this run gave no share.
	ErrNotOpen = errors.New("not every node of the vault is open")

	// ErrNotShamir is returned for a vault that opens itself. The shares of
	// such a vault are recovery shares, which do not open it.
	ErrNotShamir = errors.New("this vault opens itself with a key it gets from elsewhere, and key shares do not open it")
)

// A node that has yet to join the others opens once it has, a moment after it
// took its last share. These are how often it is asked, and for how long.
const (
	joinPoll = time.Second
	joinTime = time.Minute
)

// Nodes is what Run talks to a vault's nodes through.
type Nodes interface {
	Seal(ctx context.Context, addr string) (Seal, error)
	Unseal(ctx context.Context, addr string, share []byte) (Seal, error)
}

// Ask asks for one key share and returns it, or nothing when the person has
// no more to give.
type Ask func(ctx context.Context, prompt string) ([]byte, error)

// node is one node and what it last said.
type node struct {
	addr string
	seal Seal
	err  error
}

// ready reports whether the node can take a share.
func (n node) ready() bool { return n.err == nil && n.seal.Initialized && n.seal.Sealed }

// open reports whether the node is open.
func (n node) open() bool { return n.err == nil && n.seal.Initialized && !n.seal.Sealed }

// name is the node's address as a person knows it.
func (n node) name() string {
	host, port, err := net.SplitHostPort(n.addr)
	if err != nil || port != APIPort {
		return n.addr
	}

	return host
}

// needs is how many more shares the node needs.
func (n node) needs() int { return max(n.seal.Threshold-n.seal.Progress, 1) }

// state is the node's state in words.
func (n node) state() string {
	switch {
	case n.err != nil:
		return n.err.Error()
	case !n.seal.Initialized:
		return "not initialized, so it has yet to join the vault"
	case !n.seal.Sealed:
		return "open"
	default:
		return fmt.Sprintf("sealed, with %d of the %d keys it needs", n.seal.Progress, n.seal.Threshold)
	}
}

// Result is what a run found and did.
type Result struct {
	// Open counts the open nodes of the Nodes that the run looked at.
	Open, Nodes int

	// Gave says that a node took a share that the run gave it.
	Gave bool

	// Silent are the addresses where no node of the vault answered at the end.
	Silent []string
}

// Whole reports whether every node that the run looked at is open.
func (r Result) Whole() bool { return r.Open == r.Nodes }

// Run opens the nodes at addrs. It asks for one share at a time and gives it
// to every sealed node, until all of them are open or the person has no more
// to give. A node keeps the shares it has taken, so holders can each run this
// on their own, one after another or at the same time.
//
// It returns no error when every one of these nodes is open, and also when the person gave a
// share and every node left now waits only for further ones. Nothing it
// writes or returns holds a share.
func Run(ctx context.Context, nodes Nodes, addrs []string, ask Ask, out io.Writer) (Result, error) {
	r := &run{nodes: nodes, addrs: addrs, ask: ask, out: out}

	state, err := r.read(ctx)
	if err != nil {
		return Result{}, err
	}

	r.table(state)

	for waiting(state) > 0 {
		more, err := r.round(ctx, state)
		if err != nil {
			return Result{}, err
		}

		if !more {
			break
		}

		state, err = r.read(ctx)
		if err != nil {
			return Result{}, err
		}
	}

	err = r.finish(state)

	res := Result{Open: opened(state), Nodes: len(state), Gave: r.gave}

	for _, n := range state {
		if n.err != nil {
			res.Silent = append(res.Silent, n.addr)
		}
	}

	return res, err
}

// opened counts the open nodes.
func opened(state []node) int {
	var n int

	for _, s := range state {
		if s.open() {
			n++
		}
	}

	return n
}

type run struct {
	nodes Nodes
	addrs []string
	ask   Ask
	out   io.Writer

	// gave says that a node took a share that this run gave it.
	gave bool

	// joining are the nodes that have every share and are not open yet.
	joining []node
}

func (r *run) sayf(format string, args ...any) { _, _ = fmt.Fprintf(r.out, format+"\n", args...) }

// read asks every node for its seal.
func (r *run) read(ctx context.Context) ([]node, error) {
	state := make([]node, 0, len(r.addrs))

	for _, addr := range r.addrs {
		s, err := r.nodes.Seal(ctx, addr)
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}

		if err == nil && s.Type != "shamir" {
			return nil, ErrNotShamir
		}

		state = append(state, node{addr: addr, seal: s, err: err})
	}

	return state, nil
}

// waiting counts the nodes that can take a share.
func waiting(state []node) int {
	var n int

	for _, s := range state {
		if s.ready() {
			n++
		}
	}

	return n
}

// table says how each node is.
func (r *run) table(state []node) {
	for _, n := range state {
		r.sayf("  %s: %s", n.name(), n.state())
	}
}

// round asks for one share and gives it to every node that can take it. It
// reports false when the person has no more to give.
func (r *run) round(ctx context.Context, state []node) (bool, error) {
	var needs int

	for _, n := range state {
		if n.ready() {
			needs = max(needs, n.needs())
		}
	}

	share, err := r.ask(ctx, fmt.Sprintf("Unseal key, hidden as you type (up to %d more needed, or Enter to stop): ", needs))
	defer clear(share)

	if errors.Is(err, io.EOF) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	share = bytes.TrimSpace(share)
	if len(share) == 0 {
		return false, nil
	}

	if !LooksLikeShare(share) {
		r.sayf("That is not an unseal key, which is one line of hex or base64. No node was given it.")

		return true, nil
	}

	for _, n := range state {
		if !n.ready() {
			continue
		}

		err := r.give(ctx, n, share)
		if err != nil {
			return false, err
		}
	}

	return true, r.joined(ctx)
}

// joined waits until each node that has every share is open.
func (r *run) joined(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, joinTime)
	defer cancel()

	for _, n := range r.joining {
		for !n.open() {
			select {
			case <-ctx.Done():
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return context.Cause(ctx)
				}

				r.sayf("  %s: it took all %d keys and has not opened, so it may not reach the other nodes to join them. Its own log says why.", n.name(), n.seal.Threshold)

				return ErrNotOpen
			case <-time.After(joinPoll):
			}

			n.seal, n.err = r.nodes.Seal(ctx, n.addr)
		}

		r.sayf("  %s: open", n.name())
	}

	r.joining = nil

	return nil
}

// give gives share to one node and says what came of it.
func (r *run) give(ctx context.Context, n node, share []byte) error {
	after, err := r.nodes.Unseal(ctx, n.addr, share)

	refused := errors.Is(err, ErrRefused)
	if refused {
		after, err = r.nodes.Seal(ctx, n.addr)
	}

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	got := node{addr: n.addr, seal: after, err: err}

	switch {
	case !got.ready():
		r.gave = r.gave || got.open()
		r.sayf("  %s: %s", n.name(), got.state())
	case refused && n.needs() == 1 && after.Progress == 0:
		r.sayf("  %s: still sealed. The %d keys it was given do not open it together, so it dropped them all. "+
			"At least one is wrong or belongs to another vault, so give all %d again.", n.name(), n.seal.Threshold, n.seal.Threshold)
	case refused:
		r.sayf("  %s: it refused the key, which cannot be one of this vault's. It is %s.", n.name(), got.state())
	case after.Progress == 0:
		// A share that a node takes counts, so a count of none means that it
		// was the last one.
		r.gave = true
		r.joining = append(r.joining, n)
		r.sayf("  %s: it has all %d keys and is opening", n.name(), n.seal.Threshold)
	case after.Progress == n.seal.Progress:
		r.gave = true
		r.sayf("  %s: it already had that key. It is %s.", n.name(), got.state())
	default:
		r.gave = true
		r.sayf("  %s: %s", n.name(), got.state())
	}

	return nil
}

// finish says how the run ended.
func (r *run) finish(state []node) error {
	var (
		needs          int
		sealed, others []string
	)

	// A holder's part is done once every sealed node holds a share and only
	// waits for further ones.
	done := r.gave

	for _, n := range state {
		switch {
		case n.open():
		case n.ready():
			needs = max(needs, n.needs())
			done = done && n.seal.Progress > 0
			sealed = append(sealed, n.name())
		default:
			done = false

			others = append(others, n.name())
		}
	}

	// These can be fewer nodes than the vault has, so the count says no more.
	r.sayf("%d of the %d nodes are open.", opened(state), len(state))

	if opened(state) == len(state) {
		return nil
	}

	if needs > 0 {
		more := "1 more key"
		if needs > 1 {
			more = fmt.Sprintf("up to %d more keys", needs)
		}

		waits, keeps := "These nodes are still sealed and need", "They keep the keys they have until they restart"
		if len(sealed) == 1 {
			waits, keeps = "This node is still sealed and needs", "It keeps the keys it has until it restarts"
		}

		r.sayf("%s %s: %s. %s, so another holder can run this command to give theirs.", waits, more, strings.Join(sealed, ", "), keeps)
	}

	if len(others) > 0 {
		r.sayf("Run this command again once these nodes answer and have joined the vault: %s", strings.Join(others, ", "))
	}

	if done {
		return nil
	}

	return ErrNotOpen
}
