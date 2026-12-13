package guestboot

import (
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// The ingress verb repairs a bastion's forwarding with the same watchdog
// and unit the boot path installs, so the two cannot drift.
func TestIngressFilesAreWhatTheBootPathInstalls(t *testing.T) {
	t.Parallel()

	userData := renderedUserData(t, &cpi.InstanceRequest{Hostname: "b"})

	for cloud, watchdog := range map[bool]string{true: cloudWatchdog(), false: WatchdogScript} {
		files := IngressFiles(cloud)
		if len(files) != 2 {
			t.Fatalf("cloud %v: %d files", cloud, len(files))
		}

		if files[0].Path != WatchdogPath || files[0].Mode != "0755" || files[0].Content != watchdog {
			t.Errorf("cloud %v: the watchdog is %s %s and not the boot path's", cloud, files[0].Path, files[0].Mode)
		}

		if files[1].Path != IngressUnitPath || files[1].Mode != "0644" || files[1].Content != IngressService {
			t.Errorf("cloud %v: the unit is %s %s and not the boot path's", cloud, files[1].Path, files[1].Mode)
		}

		if IsCloudWatchdog(watchdog) != cloud {
			t.Errorf("IsCloudWatchdog of the cloud %v watchdog is %v", cloud, !cloud)
		}

		if cloud {
			for _, f := range files {
				if !strings.Contains(userData, "cat > "+f.Path+" <<") {
					t.Errorf("the cloud boot path does not install %s", f.Path)
				}
			}
		}
	}
}

// The origin file the verb writes is one the watchdog builds a table from.
func TestIngressOriginFileBuildsTheTable(t *testing.T) {
	t.Parallel()

	run := runIngressOnlyFiles(t, WatchdogScript, map[string]string{IngressOriginPath: "ingress.json"},
		map[string]string{"dmidecode": noIngressSKU}, map[string]string{"ingress.json": IngressOriginFile("10.0.0.9")})
	requireIngressOnlyBehavior(t, run)
}
