package guests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const gib = int64(1) << 30

// nodesPVE is labPVE with a list of its nodes. Two hold guests of the bloc,
// one of them is down, and pve4 and pve5 hold none.
func nodesPVE() *fakePVE {
	f := labPVE()
	f.paths["/nodes"] = `[
		{"node":"pve5","status":"offline"},
		{"node":"pve4","status":"online","type":"node","ssl_fingerprint":"` + fixtureSecret + `","cpu":0.75,"maxcpu":8,"mem":5,"maxmem":10},
		{"node":"pve1","status":"online","cpu":0.25,"maxcpu":16,"mem":21474836480,"maxmem":107374182400,"uptime":86400},
		{"node":"pve3","status":"offline","cpu":0,"maxcpu":8,"mem":0,"maxmem":107374182400},
		{"node":"pve2","status":"online","cpu":0.5,"maxcpu":4,"mem":104857600000,"maxmem":107374182400,"uptime":5}
	]`

	return f
}

func TestReadNodesGivesFiguresOnlyOfTheBlocsNodes(t *testing.T) {
	t.Parallel()

	f := nodesPVE()
	own := mustRead(t, f).Guests

	got, err := ReadNodes(context.Background(), dialed(t, f), own)
	if err != nil {
		t.Fatal(err)
	}

	want := []Node{
		{
			Name: "pve1", State: NodeOnline, CPUs: ptr(16.0), CPUPercent: ptr(25.0),
			Memory: ptr(100 * gib), MemoryUsed: ptr(20 * gib), Guests: 2,
		},
		{
			Name: "pve2", State: NodeOnline, CPUs: ptr(4.0), CPUPercent: ptr(50.0),
			Memory: ptr(100 * gib), MemoryUsed: ptr(int64(104857600000)), Guests: 1,
		},
		// What the list says of a node that is down is old or a zero.
		{Name: "pve3", State: NodeOffline, Guests: 1},
		// These hold none of the bloc's guests, so how busy they are stays here.
		{Name: "pve4", State: NodeOnline},
		{Name: "pve5", State: NodeOffline},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the nodes are\n%+v, want\n%+v", got, want)
	}
}

// manyNodes is a list of n nodes, each with its own name.
func manyNodes(n int) string {
	rows := make([]string, n)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"node":"pve%d","status":"online"}`, i)
	}

	return "[" + strings.Join(rows, ",") + "]"
}

func TestReadNodesFailsWithACode(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		status int
		body   string
		want   Code
	}{
		"refused":         {status: http.StatusForbidden, want: CodePrivilegeMissing},
		"a server error":  {status: http.StatusInternalServerError, want: CodeReadFailed},
		"no list":         {body: `null`, want: CodeAnswerUnreadable},
		"no node at all":  {body: `[]`, want: CodeAnswerUnreadable},
		"another form":    {body: `{"node":"pve1"}`, want: CodeAnswerUnreadable},
		"a name as path":  {body: `[{"node":"../access","status":"online"}]`, want: CodeAnswerUnreadable},
		"the same twice":  {body: `[{"node":"pve1","status":"online"},{"node":"pve1","status":"offline"}]`, want: CodeAnswerUnreadable},
		"too many of all": {body: manyNodes(maxNodes + 1), want: CodeAnswerUnreadable},
	} {
		f := labPVE()
		f.paths["/nodes"] = c.body
		f.status["/nodes"] = c.status

		got, err := ReadNodes(context.Background(), dialed(t, f), nil)

		var coded *Error
		if !errors.As(err, &coded) || coded.Code != c.want || got != nil {
			t.Errorf("%s gives %v and %v, want %s", name, got, err, c.want)
		}

		if err != nil && strings.Contains(err.Error(), fixtureSecret) {
			t.Errorf("%s: the error repeats the server: %v", name, err)
		}
	}
}

// TestReadNodesLeavesOutAFigureItCantTrust holds a figure that makes no
// sense to be as good as none.
func TestReadNodesLeavesOutAFigureItCantTrust(t *testing.T) {
	t.Parallel()

	onPVE1 := []Guest{{Node: "pve1", Kind: KindBosh}}

	for name, row := range map[string]string{
		"no use given":     `"maxcpu":4,"maxmem":1024`,
		"no memory":        `"maxcpu":4,"mem":0,"maxmem":0`,
		"a negative use":   `"maxcpu":4,"mem":-5,"maxmem":1024`,
		"a use of nothing": `"maxcpu":4,"mem":5`,
	} {
		f := labPVE()
		f.paths["/nodes"] = `[{"node":"pve1","status":"online",` + row + `}]`

		got, err := ReadNodes(context.Background(), dialed(t, f), onPVE1)
		if err != nil || len(got) != 1 || (got[0].Memory != nil && got[0].MemoryUsed != nil) {
			t.Errorf("%s gives %+v, %v", name, got, err)
		}
	}

	f := labPVE()
	f.paths["/nodes"] = manyNodes(maxNodes)

	if got, err := ReadNodes(context.Background(), dialed(t, f), nil); err != nil || len(got) != maxNodes {
		t.Errorf("a full list gives %d nodes, %v", len(got), err)
	}

	f.paths["/nodes"] = `[{"node":"pve1","status":"` + fixtureSecret + `","maxcpu":4,"mem":1,"maxmem":1024}]`

	got, err := ReadNodes(context.Background(), dialed(t, f), onPVE1)
	if err != nil || !reflect.DeepEqual(got, []Node{{Name: "pve1", State: stateUnknown, Guests: 1}}) {
		t.Errorf("a state that is not known gives %+v, %v", got, err)
	}
}
