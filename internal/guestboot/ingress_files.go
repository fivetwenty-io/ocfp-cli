package guestboot

import (
	"encoding/json"
	"strings"
)

// WatchdogPath and IngressUnitPath are where both boot paths install the
// watchdog and the unit that runs it with --ingress-only at boot.
const (
	WatchdogPath    = "/usr/local/sbin/ocfp-tailscale-watchdog"
	IngressUnitPath = "/etc/systemd/system/ocfp-ingress.service"
)

// cloudGuestPath is the file a cloud bastion reads in place of SMBIOS.
const cloudGuestPath = "/etc/ocfp/guest.json"

// IngressFile is a file the boot path installs for the ingress unit.
type IngressFile struct {
	Path    string
	Mode    string
	Content string
}

// IngressFiles is the watchdog and the ingress unit as the boot path
// installs them on a cloud bastion when cloud is true, and on a PVE
// bastion otherwise. The ingress verb repairs a bastion's forwarding with
// these, so it builds the table the way a boot does.
func IngressFiles(cloud bool) []IngressFile {
	watchdog := WatchdogScript
	if cloud {
		watchdog = cloudWatchdog()
	}

	return []IngressFile{
		{Path: WatchdogPath, Mode: "0755", Content: watchdog},
		{Path: IngressUnitPath, Mode: "0644", Content: IngressService},
	}
}

// IsCloudWatchdog reports whether watchdog, an installed watchdog script,
// is the cloud variant, which reads the guest file in place of SMBIOS.
func IsCloudWatchdog(watchdog string) bool {
	return strings.Contains(watchdog, cloudGuestPath)
}

// IngressOriginFile is the content of IngressOriginPath that forwards the
// web ports the SKU defaults to, 80 and 443, to origin.
func IngressOriginFile(origin string) string {
	//nolint:errchkjson // a string and a list of ints always marshal
	raw, _ := json.Marshal(struct {
		OriginIP string `json:"origin_ip"`
		Ports    []int  `json:"ports"`
	}{origin, []int{80, 443}})

	return string(raw) + "\n"
}
