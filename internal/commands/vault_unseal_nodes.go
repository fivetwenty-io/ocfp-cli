package commands

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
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

	// listFromHost is the list that this host keeps and any manifest on it,
	// which can both be out of date.
	listFromHost

	// listFromVault is the record that Genesis keeps in the vault of the
	// vault's own last deploy, with any node that this host's list adds to it.
	// Only the record says that a list is whole.
	listFromVault

	// listFromPerson is the --node flags.
	listFromPerson
)

// unsealList is the nodes that a run looks at, and how it knows them.
type unsealList struct {
	addrs []string
	from  listFrom

	// record is the nodes that the vault's own record names, and unread is why
	// it could not be read.
	record []string
	unread error

	// broken is why the list that this host keeps could not be read. It may
	// have named a node that the record doesn't, so nobody can tell which nodes
	// there are.
	broken error

	// gone are the addresses that this host's list named, that the record
	// doesn't, and where no node of the vault answered.
	gone []string
}

// title introduces the table of the nodes.
func (l unsealList) title(bloc string) string {
	switch l.from {
	case listFromVault:
		var added string
		if more := notIn(l.addrs, l.record); len(more) > 0 {
			added = fmt.Sprintf("The record of the last deploy that succeeded does not name %s, but a node of the vault answers there, so this run counts it. A later deploy that failed may have added it.\n", strings.Join(more, ", "))
		}

		return added + fmt.Sprintf("The management vault of %s has these nodes:", bloc)
	case listFromPerson:
		return fmt.Sprintf("You named these nodes of the management vault of %s:", bloc)
	case listFromTarget:
		return fmt.Sprintf("This host knows only one node of the management vault of %s, which its safe target names. Name every node with --node to open the others too:", bloc)
	case listFromHost:
	}

	return fmt.Sprintf("This host's own records name these nodes of the management vault of %s:", bloc)
}

// unsure is why nobody can take the nodes that this run checked for all of
// the vault's.
func (l unsealList) unsure() error {
	return fmt.Errorf("this run checked only %s, and it cannot tell whether the vault has other nodes, because %w. "+
		"Name every node of the vault with --node", strings.Join(l.addrs, ", "), cmp.Or(l.broken, l.unread))
}

// unsealManifest is where Genesis keeps the manifest of env's last deploy,
// unless it keeps its manifests in the vault, which is its default.
func unsealManifest(deps vaultUnsealDeps, kit, env string) string {
	return filepath.Join(deps.deployments, kit, ".genesis", "manifests", env+".yml")
}

// unsealNodes returns the nodes that the run starts with. They are the named
// ones, or else the ones in the vault's own record when it can be read, with
// the ones in this host's own list. A sealed vault can't give its record, and
// then they are the ones in the host's list and in any manifest on it, or the
// one that the host's safe target names.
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
	list := unsealList{from: listFromVault}

	kept, err := vaultunseal.KeptNodes(deps.stateHome, env)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		list.broken = err
	}

	list.record, list.unread = readRecord(ctx, deps, bloc)
	if list.unread == nil {
		list.addrs = slices.Concat(list.record, notIn(kept.Addrs, list.record))

		return list, nil
	}

	list.from, list.addrs = listFromHost, kept.Addrs

	deployed, err := deps.nodes(unsealManifest(deps, kit, env), kit)
	if err == nil {
		list.addrs = slices.Concat(list.addrs, notIn(deployed, list.addrs))
	}

	if len(list.addrs) > 0 {
		return list, nil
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

	list.from, list.addrs = listFromTarget, []string{net.JoinHostPort(u.Hostname(), port)}

	return list, nil
}

// readRecord reads the nodes in the vault's own record.
func readRecord(ctx context.Context, deps vaultUnsealDeps, bloc string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, recordTime)
	defer cancel()

	return deps.record(ctx, bloc, bloc+vault.MgmtTargetSuffix, unsealKit(deps, bloc))
}

// confirm reads the vault's own record once nodes are open, and returns l with
// it. A run that opened a node itself gives the vault time to answer.
func (l unsealList) confirm(ctx context.Context, deps vaultUnsealDeps, bloc string, opened bool, out io.Writer) (unsealList, error) {
	until := time.Now()
	if opened {
		until = until.Add(deps.recordWait)
	}

	for first := true; ; first = false {
		record, err := readRecord(ctx, deps, bloc)
		if err == nil {
			l.record, l.unread = record, nil

			return l, nil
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

// onlyIPs reports whether every address of the list is an IP address. The
// vault's own record holds those, so a host name can't be compared with it.
func (l unsealList) onlyIPs() bool {
	return !slices.ContainsFunc(l.addrs, func(addr string) bool {
		host, _, err := net.SplitHostPort(addr)

		return err != nil || net.ParseIP(host) == nil
	})
}

// missed returns the nodes that the vault's own record names and l doesn't.
func (l unsealList) missed() []string {
	if !l.onlyIPs() {
		return nil
	}

	return notIn(l.record, l.addrs)
}

// fit returns l by the vault's own record. It adds the nodes that only the
// record names. An address that the record doesn't name stays only when a node
// of the vault answers there, since a deploy that failed may have added it and
// never wrote the record.
func (l unsealList) fit(silent func(addr string) bool, out io.Writer) unsealList {
	more := notIn(l.record, l.addrs)
	if len(more) > 0 {
		_, _ = fmt.Fprintf(out, "The vault's own record also names %s.\n", strings.Join(more, ", "))
	}

	var added, gone []string

	for _, addr := range notIn(l.addrs, l.record) {
		if silent(addr) {
			gone = append(gone, addr)
		} else {
			added = append(added, addr)
		}
	}

	if len(gone) > 0 {
		_, _ = fmt.Fprintf(out, "The vault's own record no longer names %s, and no node of the vault answers there, so this run leaves that out.\n", strings.Join(gone, ", "))
	}

	l.addrs, l.from = slices.Concat(l.record, added), listFromVault
	l.gone = slices.Concat(l.gone, gone)

	return l
}

// recheck compares the list that a run went by with what the vault's own
// record names, once a node is open. It returns the list that comes of it, and
// whether the run has to look at the nodes again because the two differ.
func (l unsealList) recheck(ctx context.Context, deps vaultUnsealDeps, bloc string, res vaultunseal.Result, out io.Writer) (unsealList, bool, error) {
	got, err := l.confirm(ctx, deps, bloc, res.Gave, out)
	if err != nil || got.record == nil || l.from == listFromPerson {
		return got, false, err
	}

	got = got.fit(func(addr string) bool { return slices.Contains(res.Silent, addr) }, out)

	return got, len(notIn(got.addrs, l.addrs))+len(notIn(l.addrs, got.addrs)) > 0, nil
}

// keepNodes keeps the list on this host for the next time the vault is sealed.
// It only adds to the list, unless every node was found open under the vault's
// own CA and the record could be read. Then it also takes out the addresses
// that are gone and names them, since a deploy that failed may have added a
// node there that is only down. A run that could not keep the list is still a
// good one, so it says so and goes on.
//
// A list that can't be read is written again only from the nodes that a person
// named, since nobody else can say what it held.
func (u *unsealTrust) keepNodes(l unsealList, res vaultunseal.Result) {
	if l.record == nil {
		return
	}

	var (
		wrote bool
		off   []string
		err   error

		home, env, kit = u.deps.stateHome, u.env(), unsealKit(u.deps, u.bloc)
		sure           = res.Whole() && !u.unchecked
		all            = l.from == listFromPerson && sure && l.onlyIPs() && len(l.missed()) == 0
	)

	switch {
	case all:
		wrote, err = vaultunseal.RestoreNodes(home, env, kit, l.addrs)
	case l.from == listFromVault && sure:
		// A manifest can also have named one that is gone.
		kept, _ := vaultunseal.KeptNodes(home, env)
		off = slices.DeleteFunc(slices.Clone(l.gone), func(addr string) bool { return !slices.Contains(kept.Addrs, addr) })

		wrote, err = vaultunseal.SettleNodes(home, env, kit, l.addrs, l.gone)
	default:
		wrote, err = vaultunseal.GrowNodes(home, env, kit, l.record)
	}

	switch {
	case err != nil:
		_, _ = fmt.Fprintf(u.out, "The list of the vault's nodes could not be kept for the next time: %v\n", err)
	case wrote:
		_, _ = fmt.Fprintln(u.out, "This host now keeps the list of the vault's nodes, so the next run knows them while the vault is sealed.")
	}

	if wrote && len(off) > 0 {
		_, _ = fmt.Fprintf(u.out, "This run took %s off this host's list of the vault's nodes, because no node of the vault answers there. "+
			"If a deploy that failed added a node there, get it running and then name every node with --node.\n", strings.Join(off, ", "))
	}
}
