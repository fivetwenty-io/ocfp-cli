//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

// testSvcForgePath is the ocf tier's ocfp-1 reserved-ips record, which the
// forge service networks read their ranges from.
const testSvcForgePath = "secret/config/" + testBlocBloc + "/ocf/net/subnets/ocfp-1/reserved-ips"

// The Blacksmith step writes every forge range the record lacks before it
// deploys Blacksmith, with the addresses populate derives from the record's
// own band, and leaves the record's other keys as they were.
func TestServicesOCFWritesTheForgeRangesBeforeBlacksmith(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	want := map[string]any{
		"valkey-service_a": "192.0.2.239", "valkey-service_b": "192.0.2.251", "valkey-service_static": 0,
		"postgresql-service_a": "192.0.2.226", "postgresql-service_b": "192.0.2.238", "postgresql-service_static": 0,
		"redis-service_a": "192.0.2.213", "redis-service_b": "192.0.2.225", "redis-service_static": 0,
		"rabbitmq-service_a": "192.0.2.200", "rabbitmq-service_b": "192.0.2.212", "rabbitmq-service_static": 0,
		"mariadb-service_a": "192.0.2.187", "mariadb-service_b": "192.0.2.199", "mariadb-service_static": 0,
		"kubernetes-service_a": "192.0.2.174", "kubernetes-service_b": "192.0.2.186", "kubernetes-service_static": 0,
	}

	written := f.written[testSvcForgePath]
	if len(written) != len(want) {
		t.Errorf("wrote %d keys to the forge record, want %d", len(written), len(want))
	}

	for k, v := range want {
		if written[k] != v {
			t.Errorf("wrote %s = %v, want %v", k, written[k], v)
		}
	}

	record, err := f.v.GetAll(testSvcForgePath)
	if err != nil || record["blacksmith_ip"] != "192.0.2.67" {
		t.Errorf("the record lost its other keys: %v", err)
	}

	logged := slices.ContainsFunc(got.logs, func(l string) bool {
		return strings.HasPrefix(l, "stdout: wrote the ranges of ") && strings.Contains(l, "kubernetes-service")
	})
	if !logged {
		t.Errorf("logs %q do not say which forge ranges were written", got.logs)
	}
}

// A record that holds every forge range gets nothing written to it, so the
// update verb run again on a bloc changes no address.
func TestServicesOCFWritesNoForgeRangesTwice(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	f.mu.Lock()
	delete(f.written, testSvcForgePath)
	f.mu.Unlock()

	code, got = runServices(t, f, servicesOCFUpdateTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if _, ok := f.written[testSvcForgePath]; ok {
		t.Error("the update wrote to a forge record that held every range")
	}

	if !slices.Contains(got.logs, "stdout: the bloc's vault holds a range for each forge service network at "+testSvcForgePath) {
		t.Errorf("logs %q do not say the ranges were in place", got.logs)
	}
}

// A band with no room for a forge that Blacksmith turns on is refused
// before Blacksmith deploys, and nothing is written to the record.
func TestServicesOCFRefusesAForgeWithNoRoom(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.v.set("ocf/net/subnets/ocfp-1/reserved-ips", map[string]any{
		"blacksmith_ip": "192.0.2.67", "available_0": "192.0.2.230", "available_1": "192.0.2.254",
	})

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesForgeNetworksUnplaced)

	if msg := got.finished("blacksmith").Message; !strings.Contains(msg, "postgresql-service") || strings.Contains(msg, "valkey-service") {
		t.Errorf("the refusal %q does not name only the forge with no room", msg)
	}

	if _, ok := f.written[testSvcForgePath]; ok {
		t.Error("the refused step wrote to the forge record")
	}

	if deploys := deploysOf(f.lines(t, "calls")); slices.ContainsFunc(deploys, func(c string) bool { return strings.HasPrefix(c, "blacksmith ") }) {
		t.Errorf("deploys %q", deploys)
	}
}

// A new range that would share addresses with a key the record holds is
// refused, and nothing is written over it.
func TestServicesOCFRefusesAForgeRangeConflict(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.v.set("ocf/net/subnets/ocfp-1/reserved-ips", map[string]any{
		"blacksmith_ip": "192.0.2.67", "available_0": "192.0.2.96", "available_1": "192.0.2.254",
		"valkey-service_a": "192.0.2.200", "valkey-service_b": "192.0.2.215",
	})

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, "blacksmith", blocenv.CodeServicesForgeNetworksUnplaced)

	if msg := got.finished("blacksmith").Message; !strings.Contains(msg, "valkey-service") {
		t.Errorf("the refusal %q does not name the key in the way", msg)
	}

	if _, ok := f.written[testSvcForgePath]; ok {
		t.Error("the refused step wrote to the forge record")
	}
}
