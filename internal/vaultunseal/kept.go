package vaultunseal

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// nodesName is the file with the addresses of the vault's nodes, beside the
// kept CA certificate.
const nodesName = "nodes.json"

// ErrNodesUnreadable is returned for a kept list of nodes that is there and
// can't be read. It may name a node that nothing else names, so a caller never
// takes it for an empty list.
var ErrNodesUnreadable = errors.New("the list that this host keeps of the vault's nodes cannot be read")

// NodeList is the nodes of a vault that this host keeps, as addresses with
// their ports, and the kit that deployed them. It holds no secret. It says
// where to look and never what to trust, which is for the vault's CA to say.
type NodeList struct {
	Kit   string
	Addrs []string
}

// nodesFile is the kept list as it is written. A node on the usual port is
// only its IP address.
type nodesFile struct {
	Kit     string    `json:"kit"`
	Nodes   []string  `json:"nodes"`
	Written time.Time `json:"written"`
}

func nodesPath(stateHome, env string) string {
	return filepath.Join(stateHome, stateDir, env, nodesName)
}

// KeptNodes returns the list that this host keeps of the nodes of env's vault.
// The error is os.ErrNotExist when there is none, and ErrNodesUnreadable when
// there is one that can't be read.
func KeptNodes(stateHome, env string) (NodeList, error) {
	path := nodesPath(stateHome, env)

	b, err := os.ReadFile(path) //nolint:gosec // ocfp's own state file
	if errors.Is(err, os.ErrNotExist) {
		return NodeList{}, fmt.Errorf("read the kept list of the vault's nodes: %w", err)
	}

	if err != nil {
		return NodeList{}, fmt.Errorf("%w: %w", ErrNodesUnreadable, err)
	}

	var f nodesFile

	err = json.Unmarshal(b, &f)
	if err != nil {
		return NodeList{}, fmt.Errorf("%w: %s does not hold one", ErrNodesUnreadable, path)
	}

	if !knownKit(f.Kit) || len(f.Nodes) == 0 {
		return NodeList{}, fmt.Errorf("%w: %s names no kit or no node", ErrNodesUnreadable, path)
	}

	list := NodeList{Kit: f.Kit}

	for _, n := range f.Nodes {
		addr, ok := addrOfNode(n)
		if !ok {
			return NodeList{}, fmt.Errorf("%w: %s names a node that is not an IP address", ErrNodesUnreadable, path)
		}

		list.Addrs = append(list.Addrs, addr)
	}

	return list, nil
}

func knownKit(kit string) bool { return kit == "openbao" || kit == "vault" }

// addrOfNode is the address with its port of a node that is written as an IP
// address, with or without one.
func addrOfNode(n string) (string, bool) {
	if ip := net.ParseIP(n); ip != nil {
		return net.JoinHostPort(ip.String(), APIPort), true
	}

	host, port, err := net.SplitHostPort(n)

	ip := net.ParseIP(host)
	if err != nil || ip == nil {
		return "", false
	}

	return net.JoinHostPort(ip.String(), port), true
}

// GrowNodes adds addrs to the list that this host keeps of the nodes of env's
// vault, and takes nothing out. A list that can't be read stays as it is, and
// that is an error. It reports whether it wrote the list.
func GrowNodes(stateHome, env, kit string, addrs []string) (bool, error) {
	return keepNodes(stateHome, env, kit, addrs, nil, false)
}

// SettleNodes is GrowNodes for a run that found every node of the vault open
// and read the vault's own record. Only such a run may take gone out of the
// list. An address that another run added meanwhile is in neither, and stays.
func SettleNodes(stateHome, env, kit string, addrs, gone []string) (bool, error) {
	return keepNodes(stateHome, env, kit, addrs, gone, false)
}

// RestoreNodes is GrowNodes for a person who named every node of the vault. It
// also replaces a list that can't be read.
func RestoreNodes(stateHome, env, kit string, addrs []string) (bool, error) {
	return keepNodes(stateHome, env, kit, addrs, nil, true)
}

func keepNodes(stateHome, env, kit string, add, gone []string, replace bool) (bool, error) {
	if !knownKit(kit) || len(add) == 0 {
		return false, errors.New("keep the vault's nodes: there is no kit or no node to keep")
	}

	path := nodesPath(stateHome, env)

	release, err := lockState(path)
	if err != nil {
		return false, fmt.Errorf("keep the vault's nodes: %w", err)
	}
	defer release()

	have, err := KeptNodes(stateHome, env)
	if err != nil && !errors.Is(err, os.ErrNotExist) && (!replace || !errors.Is(err, ErrNodesUnreadable)) {
		return false, err
	}

	addrs := slices.DeleteFunc(slices.Clone(have.Addrs), func(a string) bool {
		return slices.Contains(gone, a) && !slices.Contains(add, a)
	})

	for _, a := range add {
		addr, ok := addrOfNode(a)
		if !ok {
			return false, fmt.Errorf("keep the vault's nodes: %s is not an IP address", a)
		}

		if !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
	}

	if have.Kit == kit && slices.Equal(have.Addrs, addrs) {
		return false, nil
	}

	f := nodesFile{Kit: kit, Written: time.Now().UTC().Truncate(time.Second)}

	for _, a := range addrs {
		f.Nodes = append(f.Nodes, node{addr: a}.name())
	}

	b, err := json.Marshal(f)
	if err != nil {
		return false, fmt.Errorf("keep the vault's nodes: %w", err)
	}

	err = writeState(path, append(b, '\n'))
	if err != nil {
		return false, fmt.Errorf("keep the vault's nodes: %w", err)
	}

	return true, nil
}
