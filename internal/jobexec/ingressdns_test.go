package jobexec

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
)

// testNameserver is an authoritative nameserver on a loopback UDP port. It
// answers an A question for a name in records with that address, and any
// other question with no records, and it keeps the names it was asked.
type testNameserver struct {
	conn    net.PacketConn
	records map[string]net.IP

	mu    sync.Mutex
	asked []string
}

func newTestNameserver(t *testing.T, records map[string]net.IP) *testNameserver {
	t.Helper()

	conn, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ns := &testNameserver{conn: conn, records: records}

	t.Cleanup(func() { _ = conn.Close() })

	go ns.serve()

	return ns
}

func (ns *testNameserver) port() string {
	_, port, _ := net.SplitHostPort(ns.conn.LocalAddr().String())

	return port
}

func (ns *testNameserver) names() []string {
	ns.mu.Lock()
	defer ns.mu.Unlock()

	return slices.Clone(ns.asked)
}

func (ns *testNameserver) serve() {
	buf := make([]byte, 1500)

	for {
		n, from, err := ns.conn.ReadFrom(buf)
		if err != nil {
			return
		}

		reply, ok := ns.answer(buf[:n])
		if ok {
			_, _ = ns.conn.WriteTo(reply, from)
		}
	}
}

// answer builds the reply to query, which holds one question.
func (ns *testNameserver) answer(query []byte) ([]byte, bool) {
	const header = 12

	if len(query) < header {
		return nil, false
	}

	var labels []string

	end := header
	for end < len(query) && query[end] != 0 {
		size := int(query[end])
		if end+1+size > len(query) {
			return nil, false
		}

		labels = append(labels, string(query[end+1:end+1+size]))
		end += 1 + size
	}

	end += 5 // the root label, the type, and the class
	if end > len(query) {
		return nil, false
	}

	name := strings.ToLower(strings.Join(labels, ".")) + "."
	qtype := binary.BigEndian.Uint16(query[end-4 : end-2])

	ns.mu.Lock()
	ns.asked = append(ns.asked, name)
	ns.mu.Unlock()

	ip, found := ns.records[name]
	hasA := found && qtype == 1

	reply := make([]byte, 0, end+16)
	reply = append(reply, query[0], query[1])
	// A response from an authority, which recursion is not available from.
	reply = append(reply, 0x84, 0x00)

	if !found {
		reply[3] = 0x03 // NXDOMAIN
	}

	reply = binary.BigEndian.AppendUint16(reply, 1)

	if hasA {
		reply = binary.BigEndian.AppendUint16(reply, 1)
	} else {
		reply = binary.BigEndian.AppendUint16(reply, 0)
	}

	reply = append(reply, 0, 0, 0, 0)
	reply = append(reply, query[header:end]...)

	if hasA {
		reply = append(reply, 0xc0, header, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
		reply = append(reply, ip.To4()...)
	}

	return reply, true
}

// TestAskNameserverAsksThatServer checks that the verify step's lookup
// sends its question to the nameserver it names, and to no resolver of
// this host's, with the name rooted so no search domain is tried.
func TestAskNameserverAsksThatServer(t *testing.T) {
	t.Parallel()

	ns := newTestNameserver(t, map[string]net.IP{
		"ocf.example.test.": net.ParseIP("100.64.0.7"),
	})

	var dialed []string

	var mu sync.Mutex

	dialer := &net.Dialer{}
	ask := askNameserver(ns.port(), func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()

		return dialer.DialContext(ctx, network, addr)
	})

	addrs, err := ask(t.Context(), "127.0.0.1", "ocf.example.test")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(addrs, []string{"100.64.0.7"}) {
		t.Errorf("addresses %q", addrs)
	}

	mu.Lock()
	seen := slices.Clone(dialed)
	mu.Unlock()

	for _, a := range seen {
		if a != net.JoinHostPort("127.0.0.1", ns.port()) {
			t.Errorf("dialed %s rather than the nameserver", a)
		}
	}

	if len(seen) == 0 {
		t.Error("never dialed the nameserver")
	}

	for _, name := range ns.names() {
		if name != "ocf.example.test." {
			t.Errorf("asked for %s", name)
		}
	}

	_, err = ask(t.Context(), "127.0.0.1", "missing.example.test")

	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Errorf("a name the nameserver does not hold gave %v", err)
	}
}
