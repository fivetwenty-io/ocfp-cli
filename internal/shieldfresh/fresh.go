// Package shieldfresh reads how old each SHIELD backup job's newest good
// archive is. It only reads SHIELD, and it reports job names, the times of
// their last good backups, and their status. The admin login it reads from
// SHIELD's exodus never leaves this process, and no error names a value of
// it or of anything SHIELD answered.
package shieldfresh

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
)

// The statuses of a job. A job is stale once its newest good archive is
// older than twice its schedule's interval, critical past twice that, and
// missing when it has no good archive at all.
const (
	StatusFresh    = "fresh"
	StatusStale    = "stale"
	StatusCritical = "critical"
	StatusMissing  = "missing"
)

// Why a check is not available.
const (
	ReasonNotDeployed  = "not-deployed"
	ReasonNoCredential = "no-credential" // #nosec G101 -- a status word, not a credential
)

const (
	// noScheduleLimit is how old an archive may be when SHIELD's schedule
	// does not say how often it is taken.
	noScheduleLimit = 26 * time.Hour
	timeout         = 30 * time.Second
	apiPort         = "443"
	maxAnswer       = 4 << 20
	maxJobs         = 200
	maxName         = 200
)

// ErrUnread is the error of a check that could not be made.
var ErrUnread = errors.New("SHIELD could not be read")

// Report is what one check found. Jobs is never null.
type Report struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Jobs      []Job  `json:"jobs"`
}

// Job is one backup job. LastSuccess is the Unix time of its newest good
// archive, or 0 when it has none.
type Job struct {
	Name        string `json:"name"`
	LastSuccess int64  `json:"lastSuccess"`
	Status      string `json:"status"`
}

// Options are what Read reads from.
type Options struct {
	// DeploymentsDir is the directory of the host's deployment
	// repositories.
	DeploymentsDir string
	// Reader reads SHIELD's exodus.
	Reader boshinventory.ExodusReader
	// Keep reports whether an environment is the bloc's own. Nil keeps
	// every one.
	Keep func(env string) bool
	Now  time.Time
	// Dial opens connections to SHIELD. Nil dials the network.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// Read checks the backups of the bloc's SHIELD. A bloc with no SHIELD
// environment, or whose SHIELD exodus holds no admin login, answers a
// report that is not available. Any failure to read is an error that
// matches ErrUnread.
func Read(ctx context.Context, o Options) (Report, error) {
	notAvailable := func(reason string) (Report, error) {
		return Report{Reason: reason, Jobs: []Job{}}, nil
	}

	envs, err := boshinventory.Envs(o.DeploymentsDir, "shield")
	if err != nil {
		return Report{}, fail("the deployments directory cannot be listed")
	}

	if o.Keep != nil {
		envs = slices.DeleteFunc(envs, func(e boshinventory.Env) bool { return !o.Keep(e.Name) })
	}

	if len(envs) == 0 {
		return notAvailable(ReasonNotDeployed)
	}

	// The shortest name is the plane's own environment.
	env := slices.MinFunc(envs, func(a, b boshinventory.Env) int { return len(a.Name) - len(b.Name) })

	ex, err := o.Reader.Exodus(ctx, env.Dir, env.Name)
	if err != nil {
		return Report{}, fail("SHIELD's exodus cannot be read")
	}

	vals := map[string]string{}

	for _, k := range []string{"agent_ip", "ca_cert", "admin_username", "admin_password"} {
		s, _ := ex[k].(string)
		if s == "" {
			return notAvailable(ReasonNoCredential)
		}

		vals[k] = s
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(vals["ca_cert"])) {
		return Report{}, fail("SHIELD's CA certificate is not PEM")
	}

	tr := &http.Transport{DialContext: o.Dial, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	defer tr.CloseIdleConnections()

	c := &client{c: &http.Client{Transport: tr, Timeout: timeout}, base: "https://" + net.JoinHostPort(vals["agent_ip"], apiPort)}

	err = c.login(ctx, vals["admin_username"], vals["admin_password"])
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = c.get(ctx, "/v2/auth/logout", nil) }()

	jobs, err := c.jobs(ctx, o.Now)
	if err != nil {
		return Report{}, err
	}

	return Report{Available: true, Jobs: jobs}, nil
}

// client is a session with SHIELD's API.
type client struct {
	c       *http.Client
	base    string
	session string
}

func fail(what string) error { return errors.Join(ErrUnread, errors.New(what)) }

// do sends one request and decodes a 200's body into out when out is set.
// Its errors say what was asked and the status, and nothing SHIELD said.
func (c *client) do(ctx context.Context, method, p string, body io.Reader, out any) (http.Header, error) {
	route, _, _ := strings.Cut(p, "?")

	req, err := http.NewRequestWithContext(ctx, method, c.base+p, body)
	if err != nil {
		return nil, fail("a request could not be made")
	}

	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if c.session != "" {
		req.Header.Set("X-Shield-Session", c.session)
	}

	resp, err := c.c.Do(req)
	if err != nil {
		return nil, fail("its API could not be reached")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fail(method + " " + route + " answered " + strconv.Itoa(resp.StatusCode))
	}

	if out != nil && json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out) != nil {
		return nil, fail(method + " " + route + " did not answer the JSON it documents")
	}

	return resp.Header, nil
}

func (c *client) get(ctx context.Context, p string, out any) error {
	_, err := c.do(ctx, http.MethodGet, p, nil, out)

	return err
}

func (c *client) login(ctx context.Context, user, pass string) error {
	b, err := json.Marshal(map[string]string{"username": user, "password": pass})
	if err != nil {
		return fail("the login could not be encoded")
	}

	h, err := c.do(ctx, http.MethodPost, "/v2/auth/login", strings.NewReader(string(b)), nil)
	if err != nil {
		return err
	}

	c.session = h.Get("X-Shield-Session")
	if c.session == "" {
		return fail("its login answered with no session")
	}

	return nil
}

// jobs lists every tenant's jobs with their status at now, in name order.
// A name two tenants use is followed by the tenant's.
func (c *client) jobs(ctx context.Context, now time.Time) ([]Job, error) {
	var tenants []struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	}

	err := c.get(ctx, "/v2/tenants", &tenants)
	if err != nil {
		return nil, err
	}

	out := []Job{}
	seen := map[string]bool{}

	for _, t := range tenants {
		// Only the fields named here are decoded, because a job also
		// carries its target's and store's configuration.
		var jobs []struct {
			Name     string `json:"name"`
			Schedule string `json:"schedule"`
			Target   struct {
				UUID string `json:"uuid"`
			} `json:"target"`
		}

		base := "/v2/tenants/" + url.PathEscape(t.UUID)

		err = c.get(ctx, base+"/jobs", &jobs)
		if err != nil {
			return nil, err
		}

		for _, j := range jobs {
			if len(out) == maxJobs {
				break
			}

			var archives []struct {
				TakenAt int64 `json:"taken_at"`
			}

			q := url.Values{"target": {j.Target.UUID}, "status": {"valid"}, "limit": {"1"}}

			err = c.get(ctx, base+"/archives?"+q.Encode(), &archives)
			if err != nil {
				return nil, err
			}

			var last int64
			if len(archives) > 0 {
				last = archives[0].TakenAt
			}

			name := clean(j.Name)
			if seen[name] {
				name += " (" + clean(t.Name) + ")"
			}

			seen[name] = true

			out = append(out, Job{Name: name, LastSuccess: last, Status: statusOf(j.Schedule, last, now)})
		}
	}

	slices.SortFunc(out, func(a, b Job) int { return strings.Compare(a.Name, b.Name) })

	return out, nil
}

func statusOf(schedule string, last int64, now time.Time) string {
	if last <= 0 {
		return StatusMissing
	}

	limit := noScheduleLimit
	if every := interval(schedule); every > 0 {
		limit = 2 * every
	}

	switch age := now.Sub(time.Unix(last, 0)); {
	case age > 2*limit:
		return StatusCritical
	case age > limit:
		return StatusStale
	}

	return StatusFresh
}

// The schedule forms of SHIELD's timespec grammar that name a count or a
// week of the month.
var (
	everyMinutes = regexp.MustCompile(`^every(?: (\d{1,4}))? minute`)
	everyHours   = regexp.MustCompile(`^every (\d{1,4}) hour`)
	monthWeek    = regexp.MustCompile(`^\d+(?:st|nd|rd|th) [a-z]+day`)
)

// interval returns how often a schedule runs, or 0 for one it does not
// know.
func interval(schedule string) time.Duration {
	s := strings.Join(strings.Fields(strings.ToLower(schedule)), " ")
	count := func(re *regexp.Regexp) (int, bool) {
		m := re.FindStringSubmatch(s)
		if m == nil {
			return 0, false
		}

		n, _ := strconv.Atoi(m[1])

		return max(n, 1), true
	}

	if n, ok := count(everyMinutes); ok {
		return time.Duration(n) * time.Minute
	}

	if n, ok := count(everyHours); ok {
		return time.Duration(n) * time.Hour
	}

	switch {
	case strings.HasPrefix(s, "every quarter hour"):
		return 15 * time.Minute
	case strings.HasPrefix(s, "every half hour"):
		return 30 * time.Minute
	case strings.HasPrefix(s, "hourly"), strings.HasPrefix(s, "every hour"):
		return time.Hour
	case strings.HasPrefix(s, "daily"), strings.HasPrefix(s, "every day"):
		return 24 * time.Hour
	case strings.HasPrefix(s, "monthly"), monthWeek.MatchString(s):
		return 31 * 24 * time.Hour
	case strings.HasPrefix(s, "weekly"), strings.Contains(s, "day"):
		return 7 * 24 * time.Hour
	}

	return 0
}

// clean makes a name from SHIELD safe to print: no control characters, and
// no longer than maxName bytes.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}

		return r
	}, s)
	if len(s) > maxName {
		s = strings.ToValidUTF8(s[:maxName], "")
	}

	return s
}
