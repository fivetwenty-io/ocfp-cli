package guests

import (
	"cmp"
	"context"
	"math"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The states of a node, apart from stateUnknown.
const (
	NodeOnline  = "online"
	NodeOffline = "offline"
)

// maxNodes is the most nodes that a list may have. A longer one is no
// cluster of Proxmox VE's.
const maxNodes = 256

// Node is one node of the cluster. What Proxmox VE did not say is null, and
// so is each figure of a node that isn't online or that holds none of the
// bloc's guests, because how busy such a node is says something of others.
type Node struct {
	Name  string `json:"name"`
	State string `json:"state"`

	CPUs       *float64 `json:"cpus"`
	CPUPercent *float64 `json:"cpuPercent"`
	Memory     *int64   `json:"memory"`
	MemoryUsed *int64   `json:"memoryUsed"`

	// Guests counts the bloc's own guests on the node, apart from templates.
	Guests int `json:"guests"`
}

// nodeRow is one node in the cluster's list.
type nodeRow struct {
	Node   string   `json:"node"`
	Status string   `json:"status"`
	CPU    *float64 `json:"cpu"`
	MaxCPU *float64 `json:"maxcpu"`
	Mem    *int64   `json:"mem"`
	MaxMem *int64   `json:"maxmem"`
}

// ReadNodes reads the nodes of the cluster, in the order of their names, and
// counts those of own on each. Of a node that holds none of them it gives
// the name and the state alone. An error is an *Error.
func ReadNodes(ctx context.Context, g leftover.Getter, own []Guest) ([]Node, error) {
	var rows []nodeRow

	if err := get(ctx, g, "/nodes", nil, &rows); err != nil {
		return nil, err
	}

	if len(rows) == 0 || len(rows) > maxNodes {
		return nil, &Error{Code: CodeAnswerUnreadable}
	}

	held := map[string]int{}

	for _, guest := range own {
		if guest.Kind != KindStemcell {
			held[guest.Node]++
		}
	}

	out := make([]Node, 0, len(rows))

	for _, r := range rows {
		if !nodeName.MatchString(r.Node) || slices.ContainsFunc(out, func(n Node) bool { return n.Name == r.Node }) {
			return nil, &Error{Code: CodeAnswerUnreadable}
		}

		out = append(out, nodeOf(r, held[r.Node]))
	}

	slices.SortFunc(out, func(a, b Node) int { return cmp.Compare(a.Name, b.Name) })

	return out, nil
}

// nodeOf is the node r, which holds so many of the bloc's guests.
func nodeOf(r nodeRow, held int) Node {
	out := Node{Name: r.Node, State: stateUnknown, Guests: held}

	switch r.Status {
	case NodeOnline:
		out.State = NodeOnline
	case NodeOffline:
		out.State = NodeOffline
	}

	if out.State != NodeOnline || held == 0 {
		return out
	}

	if r.MaxCPU != nil && *r.MaxCPU > 0 {
		out.CPUs = r.MaxCPU
	}

	if r.CPU != nil && *r.CPU >= 0 {
		percent := math.Round(*r.CPU*1000) / 10
		out.CPUPercent = &percent
	}

	if r.MaxMem != nil && *r.MaxMem > 0 {
		out.Memory = r.MaxMem

		if r.Mem != nil && *r.Mem >= 0 {
			out.MemoryUsed = r.Mem
		}
	}

	return out
}
