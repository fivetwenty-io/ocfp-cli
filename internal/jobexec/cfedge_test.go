package jobexec

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/md5" //nolint:gosec // the test checks the MD5 form the cf CLI accepts
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // the test checks the SHA-1 form the cf CLI accepts
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	cryptossh "golang.org/x/crypto/ssh"
)

// edgeDial dials what the edge asks for, as the test maps it, and records
// each address it was asked for.
type edgeDial struct {
	mu    sync.Mutex
	asked []string
	to    map[string]string
}

func (d *edgeDial) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.asked = append(d.asked, addr)
	to, ok := d.to[addr]
	d.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("the test has no route to %s", addr)
	}

	return (&net.Dialer{}).DialContext(ctx, network, to)
}

func TestCFEdgeRoutesTheSystemNamesToHAProxy(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "host "+r.Host)
	}))
	t.Cleanup(srv.Close)

	d := &edgeDial{to: map[string]string{"192.0.2.97:443": srv.Listener.Addr().String()}}

	e, err := startCFEdge(d.dial, "192.0.2.97", "System.Example.")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(e.Close)

	proxy, err := url.Parse(e.URL())
	if err != nil || !strings.HasPrefix(e.URL(), "http://127.0.0.1:") || strings.HasSuffix(e.URL(), ":0") {
		t.Fatalf("edge URL %q: %v", e.URL(), err)
	}

	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(proxy),
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // the test server's own certificate
	}}

	for _, u := range []string{"https://api.system.example/", "https://uaa.system.example/"} {
		status, body, err := fetch(t.Context(), client, u, 1024)
		if err != nil || status != http.StatusOK || body != "host "+strings.TrimSuffix(strings.TrimPrefix(u, "https://"), "/") {
			t.Errorf("get %s = %d %q, %v", u, status, body, err)
		}
	}

	if !slices.Equal(d.asked, []string{"192.0.2.97:443", "192.0.2.97:443"}) {
		t.Errorf("the edge dialed %q", d.asked)
	}
}

func TestCFEdgeRoute(t *testing.T) {
	t.Parallel()

	e := &cfEdge{haproxy: "192.0.2.97", domain: "system.example"}

	for in, want := range map[string]string{
		"api.system.example:443":     "192.0.2.97:443",
		"API.System.Example.:443":    "192.0.2.97:443",
		"system.example:443":         "192.0.2.97:443",
		"a.b.system.example:443":     "192.0.2.97:443",
		"login.system.example:443":   "192.0.2.97:443",
		"doppler.system.example:443": "192.0.2.97:443",
	} {
		if got, ok := e.route(in); !ok || got != want {
			t.Errorf("route(%q) = %q, %t, want %q", in, got, ok, want)
		}
	}

	for _, in := range []string{
		"ssh.system.example:2222",
		"api.system.example:8443",
		"my-app.apps.example:443",
		"notsystem.example:443",
		"api.system.example.evil:443",
		"no-port.system.example",
		"192.0.2.97:443",
		"[2001:db8::1]:443",
		"10.0.0.1:25555",
		"uaa.system.example:443/extra",
		"github.com:443",
		":443",
	} {
		if got, ok := e.route(in); ok {
			t.Errorf("route(%q) = %q, want a refusal", in, got)
		}
	}

	if got, ok := (&cfEdge{haproxy: "192.0.2.97"}).route("api.system.example:443"); ok {
		t.Errorf("an edge with no domain routed to %q", got)
	}
}

// connectTo sends req to the edge and returns the first line it answers.
func connectTo(t *testing.T, e *cfEdge, req string) string {
	t.Helper()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(e.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	_, err = io.WriteString(conn, req)
	if err != nil {
		t.Fatal(err)
	}

	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("the edge answered %q, %v", line, err)
	}

	return line
}

// The edge forwards only to the CF system domain's hosts at HAProxy, so a
// CONNECT anywhere else is refused before the edge dials anything.
func TestCFEdgeRefusesEveryOtherDestination(t *testing.T) {
	t.Parallel()

	d := &edgeDial{to: map[string]string{}}

	e, err := startCFEdge(d.dial, "192.0.2.97", "system.example")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(e.Close)

	for _, target := range []string{"github.com:443", "my-app.apps.example:443", "192.0.2.97:443", "10.0.0.1:25555", "ssh.system.example:2222", "api.system.example:80", "api.system.example.evil:443"} {
		line := connectTo(t, e, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		if !strings.HasPrefix(line, "HTTP/1.1 403") {
			t.Errorf("CONNECT %s answered %q, want 403", target, line)
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.asked) != 0 {
		t.Errorf("the edge dialed %q for refused destinations", d.asked)
	}
}

func TestCFEdgeRefusesAnythingButConnect(t *testing.T) {
	t.Parallel()

	e, err := startCFEdge((&edgeDial{}).dial, "192.0.2.97", "system.example")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(e.Close)

	for _, c := range []struct{ req, want string }{
		{"GET http://api.system.example/ HTTP/1.1\r\nHost: api.system.example\r\n\r\n", "HTTP/1.1 405"},
		{"CONNECT api.system.example:443 HTTP/1.1\r\nHost: api.system.example:443\r\n\r\n", "HTTP/1.1 502"},
	} {
		if line := connectTo(t, e, c.req); !strings.HasPrefix(line, c.want) {
			t.Errorf("the edge answered %q, want %s", line, c.want)
		}
	}
}

func TestCFEdgeCloseEndsItsTunnels(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		c, err := ln.Accept()
		if err == nil {
			// Hold the tunnel open until the edge ends it.
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
		}
	}()

	e, err := startCFEdge((&edgeDial{to: map[string]string{"192.0.2.97:443": ln.Addr().String()}}).dial, "192.0.2.97", "system.example")
	if err != nil {
		t.Fatal(err)
	}

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(e.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	_, err = io.WriteString(conn, "CONNECT api.system.example:443 HTTP/1.1\r\nHost: api.system.example:443\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)

	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "HTTP/1.1 200") {
		t.Fatalf("the edge answered %q, %v", line, err)
	}

	e.Close()

	_, err = io.ReadAll(br)
	if err != nil {
		t.Errorf("the tunnel ended with %v, want a clean end", err)
	}

	// Ask the edge's own listener rather than dialing its old port, which a
	// parallel test may have bound again.
	_, err = e.ln.Accept()
	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after close returned %v, want net.ErrClosed", err)
	}
}

func TestCFChildEnvReplacesTheProxyAndHomeAndDropsTheTrace(t *testing.T) {
	t.Parallel()

	got := cfChildEnv([]string{
		"PATH=/bin", "HTTPS_PROXY=http://corp:3128", "https_proxy=http://corp:3128",
		"NO_PROXY=.example", "no_proxy=.example", "CF_HOME=/home/u", "HTTP_PROXY=http://corp:3128",
		"CF_TRACE=true",
	}, "http://127.0.0.1:5000", "/state/cf-home")

	want := []string{
		"PATH=/bin", "HTTP_PROXY=http://corp:3128",
		"HTTPS_PROXY=http://127.0.0.1:5000", "https_proxy=http://127.0.0.1:5000", "CF_HOME=/state/cf-home",
	}
	if !slices.Equal(got, want) {
		t.Errorf("child env %q, want %q", got, want)
	}
}

func TestCFAddonEnvKeepsTheVaultOffTheEdge(t *testing.T) {
	t.Parallel()

	vault := addrHost("https://vault.example:8200/")
	got := cfAddonEnv([]string{"PATH=/bin", "NO_PROXY=.example"}, "http://127.0.0.1:5000", "/state/cf-home",
		[]string{vault, "", addrHost("https://192.0.2.10:8200"), vault, addrHost("not a url\x7f")})

	none := "vault.example,192.0.2.10," + strings.Join(edgePrivateNets, ",")
	want := []string{
		"PATH=/bin", "HTTPS_PROXY=http://127.0.0.1:5000", "https_proxy=http://127.0.0.1:5000",
		"CF_HOME=/state/cf-home", "NO_PROXY=" + none, "no_proxy=" + none,
	}
	if !slices.Equal(got, want) {
		t.Errorf("addon env %q, want %q", got, want)
	}
}

func TestHostKeyMatchesEachFingerprintForm(t *testing.T) {
	t.Parallel()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := cryptossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	key := signer.PublicKey()
	raw := key.Marshal()
	s256 := sha256.Sum256(raw)
	s1 := sha1.Sum(raw) //nolint:gosec // see the import
	m5 := md5.Sum(raw)  //nolint:gosec // see the import

	for _, want := range []string{
		base64.StdEncoding.EncodeToString(s256[:]),
		colonHex(s1[:]),
		strings.ToUpper(colonHex(m5[:])),
	} {
		if !hostKeyMatches(key, want) {
			t.Errorf("the key does not match its own fingerprint %q", want)
		}
	}

	for _, wrong := range []string{
		"", strings.Repeat("A", 43) + "=", strings.TrimSuffix(base64.StdEncoding.EncodeToString(s256[:]), "="),
		strings.Repeat("00:", 19) + "00", "SHA256:" + base64.RawStdEncoding.EncodeToString(s256[:]),
	} {
		if hostKeyMatches(key, wrong) {
			t.Errorf("the key matches %q", wrong)
		}
	}
}

func TestCFSSHCheckRunsTheCommand(t *testing.T) {
	t.Parallel()

	addr, key := startSSHTestServer(t, "cf:guid/0", "one-time", "ok\nhost\n")
	sum := sha256.Sum256(key.Marshal())
	fp := base64.StdEncoding.EncodeToString(sum[:])
	dial := (&net.Dialer{}).DialContext

	out, err := cfSSHCheck(t.Context(), dial, addr, "cf:guid/0", "one-time", fp)
	if err != nil || out != "ok\nhost\n" {
		t.Errorf("check = %q, %v", out, err)
	}

	_, err = cfSSHCheck(t.Context(), dial, addr, "cf:guid/0", "spent", fp)
	if err == nil {
		t.Error("a wrong code passed")
	}

	_, err = cfSSHCheck(t.Context(), dial, addr, "cf:guid/0", "one-time", strings.Repeat("A", 43)+"=")
	if err == nil || !strings.Contains(err.Error(), errHostKeyMismatch.Error()) {
		t.Errorf("a wrong host key gave %v", err)
	}
}

// startSSHTestServer is an ssh server that lets user in with password and
// answers any command with said, as the app's container answers
// cfSSHCommand.
func startSSHTestServer(t *testing.T, user, password, said string) (string, cryptossh.PublicKey) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := cryptossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &cryptossh.ServerConfig{
		PasswordCallback: func(c cryptossh.ConnMetadata, pw []byte) (*cryptossh.Permissions, error) {
			if c.User() == user && string(pw) == password {
				return &cryptossh.Permissions{}, nil
			}

			return nil, fmt.Errorf("denied %s", c.User())
		},
	}
	cfg.AddHostKey(signer)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go answerSSH(c, cfg, said)
		}
	}()

	return ln.Addr().String(), signer.PublicKey()
}

// answerSSH serves one ssh connection whose every command prints said.
func answerSSH(c net.Conn, cfg *cryptossh.ServerConfig, said string) {
	defer func() { _ = c.Close() }()

	_, chans, reqs, err := cryptossh.NewServerConn(c, cfg)
	if err != nil {
		return
	}

	go cryptossh.DiscardRequests(reqs)

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(cryptossh.UnknownChannelType, "")

			continue
		}

		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}

		go func() {
			defer func() { _ = ch.Close() }()

			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(false, nil)

					continue
				}

				_ = r.Reply(true, nil)
				_, _ = io.WriteString(ch, said)
				_, _ = ch.SendRequest("exit-status", false, cryptossh.Marshal(struct{ Status uint32 }{0}))

				return
			}
		}()
	}
}
