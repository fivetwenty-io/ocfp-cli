package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

// recordTime is how long one read of the vault's own record may take, and
// recordWait how long a run that opened a node tries. A vault answers only
// once enough nodes are open and have chosen a leader.
const (
	recordTime = 5 * time.Second
	recordWait = 20 * time.Second
	recordPoll = time.Second
)

var errRecordNodes = errors.New("the vault's record of its last deploy names no node addresses that can be read")

// listFrom is where a list of the vault's nodes came from.
type listFrom int

const (
	// listFromTarget is the one node that the host's safe target names.
	listFromTarget listFrom = iota

	// listFromHost is a manifest on this host, which can be out of date.
	listFromHost

	// listFromVault is the record that Genesis keeps in the vault of the
	// vault's own last deploy. Only this one says that a list is whole.
	listFromVault

	// listFromPerson is the --node flags.
	listFromPerson
)

// unsealList is the nodes that a run looks at, and how it knows them.
type unsealList struct {
	addrs []string
	from  listFrom

	// unread is why the vault's own record could not be read.
	unread error
}

// title introduces the table of the nodes.
func (l unsealList) title(bloc string) string {
	switch l.from {
	case listFromVault:
		return fmt.Sprintf("The management vault of %s has these nodes:", bloc)
	case listFromPerson:
		return fmt.Sprintf("You named these nodes of the management vault of %s:", bloc)
	case listFromTarget:
		return fmt.Sprintf("This host knows only one node of the management vault of %s, which its safe target names. Name every node with --node to open the others too:", bloc)
	case listFromHost:
	}

	return fmt.Sprintf("The last manifest on this host names these nodes of the management vault of %s:", bloc)
}

// unsure is why nobody can take the nodes that this run checked for all of
// the vault's.
func (l unsealList) unsure() error {
	return fmt.Errorf("this run checked only %s, and it cannot tell whether the vault has other nodes, because %w. "+
		"Name every node of the vault with --node", strings.Join(l.addrs, ", "), l.unread)
}

// unsealManifest is where Genesis keeps the manifest of env's last deploy,
// unless it keeps its manifests in the vault, which is its default.
func unsealManifest(deps vaultUnsealDeps, kit, env string) string {
	return filepath.Join(deps.deployments, kit, ".genesis", "manifests", env+".yml")
}

// unsealNodes returns the nodes that the run starts with. They are the named
// ones, or else the ones in the vault's own record when it can be read. A
// sealed vault can't give that, and then they are the ones in a manifest on
// this host, or the one that the host's safe target names.
func unsealNodes(ctx context.Context, deps vaultUnsealDeps, bloc string, named []string) (unsealList, error) {
	if len(named) > 0 {
		addrs := make([]string, 0, len(named))

		for _, name := range named {
			addr, err := nodeAddress(name)
			if err != nil {
				return unsealList{}, err
			}

			if !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}

		return unsealList{addrs: addrs, from: listFromPerson}, nil
	}

	env, kit := bloc+vault.MgmtTargetSuffix, unsealKit(deps, bloc)

	addrs, unread := readRecord(ctx, deps, bloc)
	if unread == nil {
		return unsealList{addrs: addrs, from: listFromVault}, nil
	}

	addrs, err := deps.nodes(unsealManifest(deps, kit, env), kit)
	if err == nil {
		return unsealList{addrs: addrs, from: listFromHost, unread: unread}, nil
	}

	raw, err := deps.targetURL(env)
	if err != nil {
		return unsealList{}, errUnsealNoNodes
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return unsealList{}, errUnsealNoNodes
	}

	port := u.Port()
	if port == "" {
		port = vaultunseal.APIPort
	}

	return unsealList{addrs: []string{net.JoinHostPort(u.Hostname(), port)}, from: listFromTarget, unread: unread}, nil
}

// readRecord reads the nodes in the vault's own record.
func readRecord(ctx context.Context, deps vaultUnsealDeps, bloc string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, recordTime)
	defer cancel()

	return deps.record(ctx, bloc, bloc+vault.MgmtTargetSuffix, unsealKit(deps, bloc))
}

// confirm reads the vault's own record once nodes are open, and returns the
// list that it gives. A run that opened a node itself gives the vault time to
// answer.
func (l unsealList) confirm(ctx context.Context, deps vaultUnsealDeps, bloc string, opened bool, out io.Writer) (unsealList, error) {
	until := time.Now()
	if opened {
		until = until.Add(deps.recordWait)
	}

	for first := true; ; first = false {
		addrs, err := readRecord(ctx, deps, bloc)
		if err == nil {
			return unsealList{addrs: addrs, from: listFromVault}, nil
		}

		if ctx.Err() != nil {
			return l, context.Cause(ctx)
		}

		l.unread = err

		if !time.Now().Before(until) {
			return l, nil
		}

		if first {
			_, _ = fmt.Fprintln(out, "Waiting for the vault to say which nodes it has.")
		}

		select {
		case <-ctx.Done():
			return l, context.Cause(ctx)
		case <-time.After(recordPoll):
		}
	}
}

// readBlocNodes reads the addresses of env's nodes from the record that
// Genesis keeps of its last deploy, once the vault that holds the bloc's
// secrets says that it is open.
func readBlocNodes(ctx context.Context, bloc, env, kit string) ([]string, error) {
	client, err := openBlocVault(ctx, bloc)
	if err != nil {
		return nil, err
	}

	data, err := vault.NewSafe(client).GetAll("secret/exodus/" + env + "/" + kit)
	if err != nil {
		return nil, fmt.Errorf("the vault's record of its last deploy cannot be read: %w", err)
	}

	return recordNodes(data)
}

// recordNodes is the node addresses in the data of a deploy's record. The
// kits give them as one string with commas, or as a list, and Genesis stores
// each entry of a list under a key of its own.
func recordNodes(data map[string]any) ([]string, error) {
	var ips []string

	switch v := data["ips"].(type) {
	case string:
		ips = strings.Split(v, ",")
	case []any:
		for _, ip := range v {
			ips = append(ips, fmt.Sprint(ip))
		}
	case nil:
		for _, key := range slices.Sorted(maps.Keys(data)) {
			if strings.HasPrefix(key, "ips[") {
				ips = append(ips, fmt.Sprint(data[key]))
			}
		}
	}

	addrs := make([]string, 0, len(ips))

	for _, ip := range ips {
		ip = strings.TrimSpace(ip)

		parsed := net.ParseIP(ip)
		if parsed == nil {
			return nil, errRecordNodes
		}

		addrs = append(addrs, net.JoinHostPort(parsed.String(), vaultunseal.APIPort))
	}

	if len(addrs) == 0 {
		return nil, errRecordNodes
	}

	return addrs, nil
}

// notIn returns the entries of a that b doesn't have.
func notIn(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(s string) bool { return slices.Contains(b, s) })
}

// missed returns the nodes that found, the vault's own list, names and l
// doesn't. A list with a host name can't be compared, since the vault's own
// record holds addresses.
func (l unsealList) missed(found unsealList) []string {
	for _, addr := range l.addrs {
		host, _, err := net.SplitHostPort(addr)
		if err != nil || net.ParseIP(host) == nil {
			return nil
		}
	}

	return notIn(found.addrs, l.addrs)
}

// recheck compares the list that a run went by with what the vault's own
// record names, once a node is open. It returns the vault's list, and whether
// the run has to look at the nodes again because the two differ.
func (l unsealList) recheck(ctx context.Context, deps vaultUnsealDeps, bloc string, opened bool, out io.Writer) (unsealList, bool, error) {
	got, err := l.confirm(ctx, deps, bloc, opened, out)
	if err != nil || got.from != listFromVault || l.from == listFromPerson {
		return got, false, err
	}

	more, old := notIn(got.addrs, l.addrs), notIn(l.addrs, got.addrs)
	if len(more) > 0 {
		_, _ = fmt.Fprintf(out, "The vault's own record also names %s.\n", strings.Join(more, ", "))
	}

	if len(old) > 0 {
		_, _ = fmt.Fprintf(out, "The vault's own record no longer names %s, so this run leaves that out.\n", strings.Join(old, ", "))
	}

	return got, len(more)+len(old) > 0, nil
}
