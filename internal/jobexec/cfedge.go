package jobexec

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/fivetwenty-io/ocfp-cli/internal/artifacts"
)

// cfDialTimeout bounds each connection the edge and the job's own checks
// open, and cfCheckTimeout each HTTP check the job makes itself.
const (
	cfDialTimeout  = 30 * time.Second
	cfCheckTimeout = 30 * time.Second
)

// cfTries is how many times a retried check runs before it fails.
const cfTries = 20

// cfEdgePort is the one port the edge forwards, HTTPS, which carries every
// call the cf CLI makes to the API, UAA, and the log endpoints.
const cfEdgePort = "443"

// cfEdge is a CONNECT proxy on the loopback that lets the CF CLI, and
// Genesis's login addon that runs it, reach CF by name when no DNS record
// names it. It forwards a CONNECT only when it names a host under the CF
// system domain on cfEdgePort, and only to HAProxy's static address; it
// refuses every other CONNECT without dialing anything. It accepts nothing
// but CONNECT, listens only on 127.0.0.1 on a port the kernel picks, and
// lives as long as the run that opens it.
type cfEdge struct {
	ln      net.Listener
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	haproxy string
	domain  string

	ctx    context.Context //nolint:containedctx // the edge's own lifetime, which close ends
	cancel context.CancelFunc

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

// startCFEdge starts an edge that sends the names under the system domain
// to haproxy.
func startCFEdge(dial func(ctx context.Context, network, addr string) (net.Conn, error), haproxy, system string) (*cfEdge, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on the loopback for the CF edge: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	e := &cfEdge{
		ln: ln, dial: dial, haproxy: haproxy, domain: strings.ToLower(strings.TrimSuffix(system, ".")),
		ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{},
	}

	e.wg.Add(1)

	go e.serve()

	return e, nil
}

// URL is the edge as a proxy URL for HTTPS_PROXY.
func (e *cfEdge) URL() string { return "http://" + e.ln.Addr().String() }

// Close stops the edge and every tunnel it holds open.
func (e *cfEdge) Close() {
	e.cancel()
	_ = e.ln.Close()

	e.mu.Lock()
	for c := range e.conns {
		_ = c.Close()
	}
	e.mu.Unlock()

	e.wg.Wait()
}

// route returns where a CONNECT to hostport goes, which is HAProxy for a
// host under the system domain on cfEdgePort, and false for anything else.
func (e *cfEdge) route(hostport string) (string, bool) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil || port != cfEdgePort || e.domain == "" {
		return "", false
	}

	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host != e.domain && !strings.HasSuffix(host, "."+e.domain) {
		return "", false
	}

	return net.JoinHostPort(e.haproxy, port), true
}

// track holds c until the edge closes, or forgets it.
func (e *cfEdge) track(c net.Conn, hold bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	if !hold {
		delete(e.conns, c)

		return true
	}

	if e.ctx.Err() != nil {
		return false
	}

	e.conns[c] = struct{}{}

	return true
}

// serve accepts connections until the edge closes.
func (e *cfEdge) serve() {
	defer e.wg.Done()

	for {
		c, err := e.ln.Accept()
		if err != nil {
			return
		}

		if !e.track(c, true) {
			_ = c.Close()

			return
		}

		e.wg.Add(1)

		go func() {
			defer e.wg.Done()
			defer e.track(c, false)
			defer func() { _ = c.Close() }()

			e.tunnel(c)
		}()
	}
}

// tunnel answers one CONNECT and copies both ways until either side ends.
func (e *cfEdge) tunnel(c net.Conn) {
	br := bufio.NewReader(c)

	_ = c.SetReadDeadline(time.Now().Add(cfDialTimeout))

	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	_ = req.Body.Close()
	_ = c.SetReadDeadline(time.Time{})

	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nConnection: close\r\n\r\n")

		return
	}

	to, ok := e.route(req.Host)
	if !ok {
		_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\n\r\n")

		return
	}

	ctx, cancel := context.WithTimeout(e.ctx, cfDialTimeout)
	up, err := e.dial(ctx, "tcp", to)

	cancel()

	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n")

		return
	}

	if !e.track(up, true) {
		_ = up.Close()

		return
	}

	defer e.track(up, false)
	defer func() { _ = up.Close() }()

	_, err = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	if err != nil {
		return
	}

	done := make(chan struct{}, 2)

	go func() {
		_, _ = io.Copy(up, br)
		closeWrite(up)

		done <- struct{}{}
	}()

	go func() {
		_, _ = io.Copy(c, up)
		closeWrite(c)

		done <- struct{}{}
	}()

	<-done
	<-done
}

// closeWrite ends the write half of c, when c has one.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// pinnedClient is an HTTP client that reaches every name through HAProxy
// at haproxy, as `curl --resolve` does. It skips verifying the server's
// certificate, because the CF deployment's TLS is self-signed.
func pinnedClient(dial func(ctx context.Context, network, addr string) (net.Conn, error), haproxy string) *http.Client {
	return &http.Client{
		Timeout: cfCheckTimeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("split %s: %w", addr, err)
				}

				return dial(ctx, network, net.JoinHostPort(haproxy, port))
			},
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // the CF deployment's TLS is self-signed, and the job checks only that it answers
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// fetch gets url through c and returns its status and up to limit bytes of
// its body.
func fetch(ctx context.Context, c *http.Client, url string, limit int64) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", fmt.Errorf("build a request for %s: %w", url, err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("get %s: %w", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return 0, "", fmt.Errorf("read %s: %w", url, err)
	}

	return resp.StatusCode, string(body), nil
}

// hostMissingBuckets asks the artifacts store for each of names and returns
// those it does not hold.
func hostMissingBuckets(ctx context.Context, ep artifacts.Endpoint, creds artifacts.Credentials, names []string) ([]string, error) {
	cli, err := artifacts.NewS3Client(ep, creds)
	if err != nil {
		return nil, fmt.Errorf("build the artifacts client: %w", err)
	}

	var missing []string

	for _, n := range names {
		_, err = cli.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(n)})

		var notFound *s3types.NotFound

		switch {
		case err == nil:
		case errors.As(err, &notFound):
			missing = append(missing, n)
		default:
			return nil, fmt.Errorf("ask for bucket %s: %w", n, err)
		}
	}

	return missing, nil
}
