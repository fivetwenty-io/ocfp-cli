package workerunit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// ErrCAPinMismatch refuses an awaited address whose CA pin names no
// certificate of the deployment's CA that await kept as root.
var ErrCAPinMismatch = errors.New("the enrollment address's CA pin names no certificate of the deployment's CA")

// Configured is what configure did.
type Configured struct {
	Prepared Prepared `json:"prepared"`
	// Changed reports that configure wrote a new enrollment address.
	Changed bool `json:"changed"`
}

// Configure is the root step that gives the bastion its enrollment
// address. It holds the address to its form, writes it to the
// root-owned enrollment file at mode 0644, prepares the signed request,
// installs the units, and restarts the service, which then asks with
// the new request.
func (h Host) Configure(ctx context.Context, raw string) (Configured, error) {
	out, err := h.adopt(ctx, raw)
	if err != nil {
		return Configured{}, err
	}

	if err := h.StartService(ctx); err != nil {
		return Configured{}, err
	}

	return out, nil
}

// adopt writes the address, prepares, and installs the units.
func (h Host) adopt(ctx context.Context, raw string) (Configured, error) {
	raw = strings.TrimSpace(raw)

	if v := h.finished(); v != "" {
		return Configured{}, fmt.Errorf("%w (version %s)", ErrWorkerInstalled, v)
	}

	if _, err := parseEnrollment(raw); err != nil {
		return Configured{}, err
	}

	if err := h.ensureParents(EnrollmentPath); err != nil {
		return Configured{}, err
	}

	changed, err := h.Rules.Place(h.p(EtcDir), "enrollment", []byte(raw+"\n"), h.RootUID, h.RootGID, 0o644,
		Expect{UID: h.RootUID, Mode: 0o644, Limit: enroll.MaxAddress + 1})
	if err != nil {
		return Configured{}, err
	}

	prepared, err := h.Prepare(ctx)
	if err != nil {
		return Configured{}, err
	}

	if err := h.InstallUnits(ctx); err != nil {
		return Configured{}, err
	}

	return Configured{Prepared: prepared, Changed: changed}, nil
}

// ConfigureFromAwait adopts the address the service got from the
// hosting route. It reads the service's await files under the file
// rules, and it checks the address's CA pin against the deployment's
// CA that await kept in the root-only await directory, never against
// the service's copy. It then configures the bastion as Configure does,
// deletes both await directories, removes the configure units, and
// restarts the service in its normal mode.
func (h Host) ConfigureFromAwait(ctx context.Context) (Configured, error) {
	ca, err := h.readRoot(AwaitRootDir+"/"+caFile, Expect{UID: h.RootUID, Mode: 0o600, Limit: enroll.MaxCAFile})
	if err != nil {
		return Configured{}, fmt.Errorf("reading the deployment's CA that await kept: %w", err)
	}

	svcUID, _, err := h.serviceIDs(ctx, false)
	if err != nil {
		return Configured{}, err
	}

	svcFile := Expect{UID: svcUID, Mode: 0o600, Limit: enroll.MaxSmallFile}
	dir := h.p(AwaitDir)

	if _, err := h.Rules.ReadFound(dir, readyFile, svcFile); err != nil {
		return Configured{}, fmt.Errorf("the awaited address is not ready: %w", err)
	}

	raw, err := h.Rules.ReadFound(dir, awaitAddrFile, svcFile)
	if err != nil {
		return Configured{}, err
	}

	addr, err := parseEnrollment(string(raw))
	if err != nil {
		h.logf("refused %s: %v; the file is left in place", AwaitDir+"/"+awaitAddrFile, err)

		return Configured{}, err
	}

	if !pinNamesCA(addr, ca) {
		h.logf("refused %s: %v; the file is left in place", AwaitDir+"/"+awaitAddrFile, ErrCAPinMismatch)

		return Configured{}, ErrCAPinMismatch
	}

	out, err := h.adopt(ctx, string(raw))
	if err != nil {
		return Configured{}, err
	}

	for _, d := range []string{AwaitRootDir, AwaitDir} {
		if err := os.RemoveAll(h.p(d)); err != nil {
			return Configured{}, fmt.Errorf("removing %s: %w", d, err)
		}
	}

	if err := h.removeUnits(ctx, []string{ConfigurePathUnit}, ConfigurePathUnit, ConfigureServiceUnit); err != nil {
		return Configured{}, err
	}

	if err := h.StartService(ctx); err != nil {
		return Configured{}, err
	}

	return out, nil
}

// Awaited is what await did.
type Awaited struct {
	// Configured reports that the bastion already had an address or a
	// worker, so await changed nothing.
	Configured bool `json:"configured"`
}

// Await is the root step the hosting bloc's deploy runs. It keeps the
// hosting route's URL and the deployment's CA in the root-only await
// directory, hands the service the URL, the CA, and the token in its
// own await directory, each at mode 0600, and starts the service in its
// waiting mode with the configure path unit watching for its answer. A
// bastion that already has an address or a worker is left as it is, so
// every later deploy's hook changes nothing.
func (h Host) Await(ctx context.Context, route, token string, ca []byte) (Awaited, error) {
	route, token = strings.TrimSpace(route), strings.TrimSpace(token)

	if err := validRoute(route); err != nil {
		return Awaited{}, err
	}

	if err := validToken(token); err != nil {
		return Awaited{}, err
	}

	if len(ca) > enroll.MaxCAFile || len(parseCerts(ca)) == 0 {
		return Awaited{}, fmt.Errorf("the deployment's CA must be PEM certificates within %d bytes", enroll.MaxCAFile)
	}

	_, err := h.readRoot(EnrollmentPath, Expect{UID: h.RootUID, Mode: 0o644, Limit: enroll.MaxAddress + 1})
	if err == nil || installedVersion(h.Layout) != "" {
		h.logf("this bastion has an enrollment address or a worker already, so await changes nothing")

		return Awaited{Configured: true}, nil
	}

	if !errors.Is(err, ErrMissing) {
		return Awaited{}, err
	}

	if err := h.keepAwait(ctx, route, token, ca); err != nil {
		return Awaited{}, err
	}

	if err := h.InstallUnits(ctx); err != nil {
		return Awaited{}, err
	}

	if err := h.Sys.Systemctl(ctx, "enable", "--now", ConfigurePathUnit); err != nil {
		return Awaited{}, err
	}

	if err := h.StartService(ctx); err != nil {
		return Awaited{}, err
	}

	return Awaited{}, nil
}

// keepAwait writes the root-only copies and the service's copies.
func (h Host) keepAwait(ctx context.Context, route, token string, ca []byte) error {
	svcUID, svcGID, err := h.serviceIDs(ctx, true)
	if err != nil {
		return err
	}

	if err := h.ensureParents(AwaitRootDir); err != nil {
		return err
	}

	if err := h.ensureDir(AwaitRootDir, h.RootUID, h.RootGID, 0o700); err != nil {
		return err
	}

	if err := h.ensureParents(StateDir); err != nil {
		return err
	}

	if err := h.ensureDir(StateDir, svcUID, svcGID, 0o755); err != nil {
		return err
	}

	if err := h.ensureDir(AwaitDir, svcUID, svcGID, 0o700); err != nil {
		return err
	}

	for _, f := range []struct {
		dir, name string
		data      []byte
		uid, gid  int
	}{
		{AwaitRootDir, awaitURLFile, []byte(route + "\n"), h.RootUID, h.RootGID},
		{AwaitRootDir, caFile, ca, h.RootUID, h.RootGID},
		{AwaitDir, awaitURLFile, []byte(route + "\n"), svcUID, svcGID},
		{AwaitDir, awaitTokenFile, []byte(token + "\n"), svcUID, svcGID},
		{AwaitDir, caFile, ca, svcUID, svcGID},
	} {
		want := Expect{UID: f.uid, Mode: 0o600, Limit: enroll.MaxSmallFile}

		if _, err := h.Rules.Place(h.p(f.dir), f.name, f.data, f.uid, f.gid, 0o600, want); err != nil {
			return err
		}
	}

	return nil
}
