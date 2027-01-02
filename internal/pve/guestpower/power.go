package guestpower

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The codes of a request that did not end well, beside those of the package
// guests.
const (
	CodeCertificateUnverified guests.Code = "PVE_CERTIFICATE_UNVERIFIED"
	CodeTaskFailed            guests.Code = "PVE_TASK_FAILED"
	CodeOutcomeUnknown        guests.Code = "PVE_OUTCOME_UNKNOWN"
)

// shutdownSeconds is how long Proxmox VE gives a guest to shut down. One
// that takes longer keeps running, because nothing here forces it off.
const shutdownSeconds = 180

// bootSlack is how many seconds longer than the time since a reboot was
// asked for a guest may say it has run.
const bootSlack = 5

// Client reads Proxmox VE and can ask it for a change.
type Client interface {
	leftover.Getter
	PostCtx(ctx context.Context, path string, params map[string]any) (any, error)
}

// Error is a change that did not go through, or whose end is not known. Its
// text never repeats what the server said.
type Error struct {
	Code guests.Code
	Text string
}

// Error gives the code and what it means.
func (e *Error) Error() string { return string(e.Code) + ": " + e.Text }

// Open returns a client for the Proxmox VE that the bloc config names. It
// refuses a config that doesn't have the server's certificate verified,
// since another machine could then take the token or answer for Proxmox VE.
func Open(cfg *config.Config) (Client, error) {
	if cfg != nil && (!cfg.VerifySSL || strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.APIEndpoint)), "http://")) {
		return nil, &Error{Code: CodeCertificateUnverified, Text: "the bloc's config doesn't have the certificate of Proxmox VE verified, so nothing is changed through it; set verify_ssl, and name the file with Proxmox's own CA in api_ca_file unless this host trusts the certificate already"}
	}

	g, err := leftover.Dial(cfg)
	if err != nil {
		return nil, openError(err)
	}

	c, ok := g.(Client)
	if !ok {
		return nil, leftover.ErrConfig
	}

	return c, nil
}

// openError is what a failed Dial amounts to. An unusable CA file is a
// certificate that nobody can verify, and the reason is the one that Dial
// found, since the file may be another by now.
func openError(err error) error {
	if why := cafile.Reason(err); why != "" {
		return &Error{Code: CodeCertificateUnverified, Text: why}
	}

	return err
}

// upid matches the ID that Proxmox VE gives the work it does for a request,
// and its group is the node that does it.
var upid = regexp.MustCompile(`^UPID:([A-Za-z0-9][A-Za-z0-9.-]{0,62}):[0-9A-Fa-f]+:[0-9A-Fa-f]+:[0-9A-Fa-f]+:[a-z]+:[0-9]+:[A-Za-z0-9_.@!+=-]+:$`)

// Send asks Proxmox VE for the action on the guest vmid of node, once, and
// returns the UPID of the work. The UPID holds the name of a user, so it
// never leaves this host. An error is an *Error, and CodeOutcomeUnknown is
// one after which the action may still have started.
func Send(ctx context.Context, c Client, action Action, node string, vmid int) (string, error) {
	params := map[string]any{}

	switch action {
	case Start, Migrate, Backup:
	case Shutdown:
		params["timeout"], params["forceStop"] = shutdownSeconds, 0
	case Reboot:
		params["timeout"] = shutdownSeconds
	}

	return post(ctx, c, fmt.Sprintf("/nodes/%s/qemu/%d/status/%s", node, vmid, action), params, "change the power of a guest, which takes VM.PowerMgmt")
}

// SendMove asks Proxmox VE to move the guest vmid of node to target, once,
// and answers as Send does. A guest that runs is moved while it runs. The
// request never asks for a copy of a local disk, since the copy gets a name
// that the guest's owner doesn't know.
func SendMove(ctx context.Context, c Client, node string, vmid int, target string, runs bool) (string, error) {
	params := map[string]any{"target": target}
	if runs {
		params["online"] = 1
	}

	return post(ctx, c, fmt.Sprintf("/nodes/%s/qemu/%d/migrate", node, vmid), params, "move a guest to another node, which takes VM.Migrate")
}

// lockMinutes is how long a backup waits for Proxmox VE's other backups of
// that node before it gives up.
const lockMinutes = 1

// SendBackup asks Proxmox VE for a backup of the guest vmid of node on
// storage, once, and answers as Send does. The guest keeps running. The
// request says that no older backup is removed, because Proxmox VE removes
// some by the storage's own rules when nobody says so.
func SendBackup(ctx context.Context, c Client, node string, vmid int, storage, note string) (string, error) {
	return post(ctx, c, fmt.Sprintf("/nodes/%s/vzdump", node), map[string]any{
		"vmid": vmid, "storage": storage, "mode": "snapshot", "compress": "zstd",
		"remove": 0, "lockwait": lockMinutes, "notes-template": note,
	}, "make a backup on that storage, which takes VM.Backup and Datastore.AllocateSpace")
}

// post sends one request for work, and returns the UPID of that work. may
// is what the token needs to be allowed to do.
func post(ctx context.Context, c Client, path string, params map[string]any, may string) (string, error) {
	got, err := c.PostCtx(ctx, path, params)
	if err != nil {
		return "", sendError(err, may)
	}

	id, _ := got.(string)
	if !upid.MatchString(id) {
		return "", &Error{Code: CodeOutcomeUnknown, Text: "Proxmox VE took the request and didn't say what it does about it"}
	}

	return id, nil
}

// sendError is what a failed request amounts to. Proxmox VE turns a request
// down with a status of its own. Any other failure can come after the
// request arrived.
func sendError(err error, may string) *Error {
	var (
		auth *pveapierrors.AuthenticationError
		perm *pveapierrors.PermissionError
		dial *net.OpError
	)

	switch {
	case errors.As(err, &auth):
		return &Error{Code: guests.CodeAccessRefused, Text: "Proxmox VE refused the bloc's token"}
	case errors.As(err, &perm):
		return &Error{Code: guests.CodePrivilegeMissing, Text: "the bloc's token may not " + may}
	case errors.As(err, &dial) && dial.Op == "dial":
		return &Error{Code: guests.CodeUnreachable, Text: "Proxmox VE did not answer, and the request was never sent"}
	}

	if status := statusOf(err); status >= http.StatusBadRequest && status <= http.StatusNotImplemented {
		return &Error{Code: CodeTaskFailed, Text: fmt.Sprintf("Proxmox VE turned the request down with HTTP %d, and nothing was started", status)}
	}

	return &Error{Code: CodeOutcomeUnknown, Text: "the connection to Proxmox VE broke off during the request"}
}

func statusOf(err error) int {
	var (
		api   *pveapierrors.APIError
		param *pveapierrors.ParameterError
	)

	switch {
	case errors.As(err, &param):
		return param.HTTPCode
	case errors.As(err, &api):
		return api.HTTPCode
	default:
		return 0
	}
}

// Ended is how the work for a request ended.
type Ended string

// The ends of a request's work. Running is that of work that hasn't ended.
const (
	Running  Ended = "running"
	OK       Ended = "ok"
	Warnings Ended = "warnings"
	Failed   Ended = "failed"
)

// Status reads how the work id stands.
func Status(ctx context.Context, g leftover.Getter, id string) (Ended, error) {
	m := upid.FindStringSubmatch(id)
	if m == nil {
		return "", &Error{Code: CodeOutcomeUnknown, Text: "the record of the request names no work of Proxmox VE"}
	}

	data, err := g.GetCtx(ctx, fmt.Sprintf("/nodes/%s/tasks/%s/status", m[1], id), nil)
	if err != nil {
		return "", &Error{Code: CodeOutcomeUnknown, Text: "Proxmox VE didn't say how the work stands (" + leftover.Describe(err) + ")"}
	}

	var got struct {
		Status string `json:"status"`
		Exit   string `json:"exitstatus"`
	}

	raw, err := json.Marshal(data)
	if err == nil {
		err = json.Unmarshal(raw, &got)
	}

	switch {
	case err != nil:
	case got.Status == "running":
		return Running, nil
	case got.Status != "stopped":
	case got.Exit == "OK":
		return OK, nil
	case strings.HasPrefix(got.Exit, "WARNINGS"):
		return Warnings, nil
	default:
		return Failed, nil
	}

	return "", &Error{Code: CodeOutcomeUnknown, Text: "Proxmox VE described the work in a form that this command does not know"}
}

// Pace is how often something is asked again, and for how long.
type Pace struct {
	Every time.Duration
	For   time.Duration
}

// poll calls ask until it says that it is done, and returns false when p or
// ctx ends first.
func (p Pace) poll(ctx context.Context, ask func(context.Context) bool) bool {
	ctx, cancel := context.WithTimeout(ctx, p.For)
	defer cancel()

	for {
		if ask(ctx) {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(p.Every):
		}
	}
}

// Wait follows the work id until it ends. A read that fails is tried again,
// since the work goes on without it. It fails with CodeOutcomeUnknown when p
// or ctx ends first.
func Wait(ctx context.Context, g leftover.Getter, id string, p Pace) (Ended, error) {
	var end Ended

	done := p.poll(ctx, func(ctx context.Context) bool {
		got, err := Status(ctx, g, id)
		end = got

		return err == nil && got != Running
	})
	if !done {
		return "", &Error{Code: CodeOutcomeUnknown, Text: "the work was still going on, or couldn't be read, when this run stopped following it"}
	}

	return end, nil
}

// Begun follows the work id until Proxmox VE shows that it goes on or has
// ended. A read that fails is tried again. It fails with CodeOutcomeUnknown
// when p or ctx ends first.
func Begun(ctx context.Context, g leftover.Getter, id string, p Pace) (Ended, error) {
	var end Ended

	done := p.poll(ctx, func(ctx context.Context) bool {
		got, err := Status(ctx, g, id)
		end = got

		return err == nil
	})
	if !done {
		return "", &Error{Code: CodeOutcomeUnknown, Text: "Proxmox VE took the request, and nothing could be read of the work in time"}
	}

	return end, nil
}

// Verify reads the guest until it is as the action, asked for at asked,
// leaves it. Proxmox VE can end its work some seconds before that, as when
// its high availability manager starts the guest.
func Verify(ctx context.Context, g leftover.Getter, action Action, node string, vmid int, asked time.Time, p Pace) error {
	return p.verify(ctx, func(ctx context.Context) (bool, error) {
		state, uptime, err := guests.Now(ctx, g, node, vmid)

		switch {
		case err != nil:
			return false, err //nolint:wrapcheck // only that it failed counts
		case action == Shutdown:
			return state == guests.StateStopped, nil
		case action == Reboot && uptime > int64(time.Since(asked)/time.Second)+bootSlack:
			return false, nil
		default:
			return state == guests.StateRunning, nil
		}
	})
}

// VerifyMove reads the guest until it is on target in state, with no lock.
func VerifyMove(ctx context.Context, g leftover.Getter, target string, vmid int, state string, p Pace) error {
	return p.verify(ctx, func(ctx context.Context) (bool, error) {
		return guests.At(ctx, g, target, vmid, state) //nolint:wrapcheck // only that it failed counts
	})
}

// verify calls look until it says that the guest is as it should be.
func (p Pace) verify(ctx context.Context, look func(context.Context) (bool, error)) error {
	read := false

	done := p.poll(ctx, func(ctx context.Context) bool {
		ok, err := look(ctx)

		// A read that the end of the wait cut off says nothing new.
		if ctx.Err() == nil {
			read = err == nil
		}

		return err == nil && ok
	})

	switch {
	case done:
		return nil
	case read:
		return &Error{Code: CodeTaskFailed, Text: "Proxmox VE ended its work, and the guest is not as the action should leave it"}
	default:
		return &Error{Code: CodeOutcomeUnknown, Text: "Proxmox VE ended its work, and the guest couldn't be read afterward"}
	}
}
