package workerunit

import (
	"context"
	"errors"
	"fmt"
)

// unitsDir is systemd's directory of administrator units.
const unitsDir = "/etc/systemd/system"

// The enrollment's units. Their names are generic, and nothing in them
// names the managing system.
const (
	EnrollUnit           = "bloc-enroll.service"
	InstallPathUnit      = "bloc-enroll-install.path"
	InstallServiceUnit   = "bloc-enroll-install.service"
	ConfigurePathUnit    = "bloc-enroll-configure.path"
	ConfigureServiceUnit = "bloc-enroll-configure.service"
)

// The service's exit statuses that systemd must not restart it after:
// 2 when the bastion has no enrollment address, and 3 when a person
// removed the worker or the hosting route closed.
const (
	ExitNotConfigured = 2
	ExitStopped       = 3
)

// enrollUnitText runs the service as bloc-enroll with least privilege.
// Its state directory is its only writable path, and the root-only
// paths it must never read are made inaccessible to it as well.
const enrollUnitText = `# Managed by OCFP. 'ocfp worker enroll' writes this file, and the install
# job removes it once the bloc worker is installed.
[Unit]
Description=OCFP bloc worker enrollment
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
User=bloc-enroll
Group=bloc-enroll
ExecStart=/usr/local/bin/ocfp --no-log worker enroll run
Restart=on-failure
RestartSec=30
RestartPreventExitStatus=2 3
Environment=HOME=/var/lib/bloc-enroll
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
CapabilityBoundingSet=
AmbientCapabilities=
StateDirectory=bloc-enroll
StateDirectoryMode=0755
InaccessiblePaths=-/etc/ssh -/etc/bloc-worker/pending -/etc/bloc-worker/await

[Install]
WantedBy=multi-user.target
`

const installPathText = `# Managed by OCFP. 'ocfp worker enroll' writes this file, and the install
# job removes it once the bloc worker is installed.
[Unit]
Description=Install the bloc worker once its download is verified

[Path]
PathModified=/var/lib/bloc-enroll/staging/ready
Unit=bloc-enroll-install.service

[Install]
WantedBy=multi-user.target
`

const installServiceText = `# Managed by OCFP. 'ocfp worker enroll' writes this file, and the install
# job removes it once the bloc worker is installed.
[Unit]
Description=Install the verified bloc worker

[Service]
Type=oneshot
Environment=HOME=/root
ExecStart=/usr/local/bin/ocfp --no-log worker enroll install
`

const configurePathText = `# Managed by OCFP. 'ocfp worker enroll await' writes this file, and
# configure removes it once it adopts the awaited address.
[Unit]
Description=Adopt the enrollment address the hosting route gave

[Path]
PathModified=/var/lib/bloc-enroll/await/ready
Unit=bloc-enroll-configure.service

[Install]
WantedBy=multi-user.target
`

const configureServiceText = `# Managed by OCFP. 'ocfp worker enroll await' writes this file, and
# configure removes it once it adopts the awaited address.
[Unit]
Description=Adopt the awaited enrollment address

[Service]
Type=oneshot
Environment=HOME=/root
ExecStart=/usr/local/bin/ocfp --no-log worker enroll configure --from-await
`

// enrollUnits are the units' names and texts.
var enrollUnits = []struct{ name, text string }{
	{EnrollUnit, enrollUnitText},
	{InstallPathUnit, installPathText},
	{InstallServiceUnit, installServiceText},
	{ConfigurePathUnit, configurePathText},
	{ConfigureServiceUnit, configureServiceText},
}

// UnitText returns the text of the enrollment unit name.
func UnitText(name string) (string, bool) {
	for _, u := range enrollUnits {
		if u.name == name {
			return u.text, true
		}
	}

	return "", false
}

// InstallUnits writes the units into systemd's directory, each at mode
// 0644 owned by root, and reloads systemd when one changed. It enables
// and starts the install path unit, so a verified download installs as
// soon as the service stages it.
func (h Host) InstallUnits(ctx context.Context) error {
	dir := h.p(unitsDir)
	changed := false

	if err := h.ensureParents(unitsDir + "/" + EnrollUnit); err != nil {
		return err
	}

	for _, u := range enrollUnits {
		wrote, err := h.Rules.Place(dir, u.name, []byte(u.text), h.RootUID, h.RootGID, 0o644,
			Expect{UID: h.RootUID, Limit: 64 << 10})
		if err != nil {
			return err
		}

		changed = changed || wrote
	}

	if changed {
		if err := h.Sys.Systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}

	return h.Sys.Systemctl(ctx, "enable", "--now", InstallPathUnit)
}

// StartService enables the enrollment service and restarts it, so it
// reads the inputs prepare just placed.
func (h Host) StartService(ctx context.Context) error {
	if err := h.Sys.Systemctl(ctx, "enable", EnrollUnit); err != nil {
		return err
	}

	return h.Sys.Systemctl(ctx, "restart", EnrollUnit)
}

// removeUnits stops and disables the units of stop, deletes the files
// of names, and reloads systemd. The step that runs inside one of the
// units never names its own unit in stop, so it is not stopped halfway.
// A unit that is already gone is not an error, so a rerun after an
// interruption finishes the removal.
func (h Host) removeUnits(ctx context.Context, stop []string, names ...string) error {
	args := append([]string{"disable", "--now"}, stop...)
	if err := h.Sys.Systemctl(ctx, args...); err != nil {
		h.logf("disabling %v: %v; the unit files are removed anyway", stop, err)
	}

	for _, name := range names {
		if err := h.Rules.Remove(h.p(unitsDir), name); err != nil {
			return fmt.Errorf("removing %s: %w", name, err)
		}
	}

	return h.Sys.Systemctl(ctx, "daemon-reload")
}

// Setup is prepare's whole root step. It prepares the signed request,
// installs or refreshes the units, and enables the install path unit.
// With start it also enables and restarts the service. On a bastion
// with no enrollment address it installs the units, leaves the service
// stopped, and returns ErrNotConfigured, so a later address only has to
// start it. On a bastion whose worker is installed it changes nothing
// and returns ErrWorkerInstalled.
func (h Host) Setup(ctx context.Context, start bool) (Prepared, error) {
	out, err := h.Prepare(ctx)
	if errors.Is(err, ErrNotConfigured) {
		if uerr := h.InstallUnits(ctx); uerr != nil {
			return Prepared{}, uerr
		}

		return Prepared{}, err
	}

	if err != nil {
		return Prepared{}, err
	}

	if err := h.InstallUnits(ctx); err != nil {
		return Prepared{}, err
	}

	if start {
		if err := h.StartService(ctx); err != nil {
			return Prepared{}, err
		}
	}

	return out, nil
}

// SetupShown is Setup as the bootstrap reports it. A bastion with no
// enrollment address and one whose worker is installed are not failures
// there, so each comes back as what show would print.
func (h Host) SetupShown(ctx context.Context, start bool) (Shown, error) {
	out, err := h.Setup(ctx, start)

	switch {
	case errors.Is(err, ErrNotConfigured):
		return Shown{NoAddress: true}, nil
	case errors.Is(err, ErrWorkerInstalled):
		shown, err := Show(h.Layout)
		if err != nil {
			return Shown{}, fmt.Errorf("reading the installed worker: %w", err)
		}

		return shown, nil
	case err != nil:
		return Shown{}, err
	}

	return Shown{Prepared: out}, nil
}
