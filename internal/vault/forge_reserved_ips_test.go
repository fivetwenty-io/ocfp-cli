package vault

import (
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forgeSliceKeys is every key the forge slices write, so a test can assert
// a slice's absence as well as its presence.
func forgeSliceKeys() []string {
	keys := make([]string, 0, 3*len(forgeServiceNetworks)) //nolint:mnd

	for _, network := range forgeServiceNetworks {
		keys = append(keys, network+"_a", network+"_b", network+"_static")
	}

	return keys
}

// The forge networks Blacksmith's kit generates (valkey-service,
// postgresql-service, redis-service, rabbitmq-service, mariadb-service,
// and kubernetes-service) read marker keys from the ocf tier's ocfp-1
// reserved-ips. Each forge gets an 11-address dynamic slice at the tail of
// the band, bounded by exclusive _a/_b markers, with _static set to 0 so
// the slice is a dynamic pool. Valkey and postgresql keep the addresses
// they had before the other four forges joined them.
func TestReservedIPs_OcfSubnetOneCarriesForgeSlices(t *testing.T) {
	cidr := "10.109.24.0/22"

	ocf, err := reservedIPsForSubnet(cidr, "ocf", 1, &config.Config{}, logger.Get())
	require.NoError(t, err)

	want := map[string]any{
		"valkey-service_a":          "10.109.27.239",
		"valkey-service_b":          "10.109.27.251",
		"valkey-service_static":     0,
		"postgresql-service_a":      "10.109.27.226",
		"postgresql-service_b":      "10.109.27.238",
		"postgresql-service_static": 0,
		"redis-service_a":           "10.109.27.213",
		"redis-service_b":           "10.109.27.225",
		"redis-service_static":      0,
		"rabbitmq-service_a":        "10.109.27.200",
		"rabbitmq-service_b":        "10.109.27.212",
		"rabbitmq-service_static":   0,
		"mariadb-service_a":         "10.109.27.187",
		"mariadb-service_b":         "10.109.27.199",
		"mariadb-service_static":    0,
		"kubernetes-service_a":      "10.109.27.174",
		"kubernetes-service_b":      "10.109.27.186",
		"kubernetes-service_static": 0,
	}

	for key, value := range want {
		assert.Equal(t, value, ocf[key], key)
	}
}

func TestReservedIPs_ForgeSlicesStayOnOcfSubnetOne(t *testing.T) {
	cidr := "10.109.24.0/22"

	for _, tc := range []struct {
		envType string
		num     int
	}{{"ocf", 0}, {"ocf", 2}, {"mgmt", 1}} {
		got, err := reservedIPsForSubnet(cidr, tc.envType, tc.num, &config.Config{}, logger.Get())
		require.NoError(t, err)

		for _, key := range forgeSliceKeys() {
			assert.NotContains(t, got, key, "%s subnet %d", tc.envType, tc.num)
		}
	}
}

// A bloc whose ocfp-1 subnet is larger than its ocf band, such as the
// lab's /20 holding a tiered /22 band, places the forge slices at the top
// of the band, never past it at the top of the subnet.
func TestForgeSlicesHangFromTheOcfBandEnd(t *testing.T) {
	ips := map[string]any{"available_0": "10.116.40.96", "available_1": "10.116.43.254"}

	unplaced, err := addForgeSlices(ips, "10.116.32.0/20", "ocf", 1)
	require.NoError(t, err)
	assert.Empty(t, unplaced)

	want := map[string]any{
		"valkey-service_a":          "10.116.43.239",
		"valkey-service_b":          "10.116.43.251",
		"valkey-service_static":     0,
		"postgresql-service_a":      "10.116.43.226",
		"postgresql-service_b":      "10.116.43.238",
		"postgresql-service_static": 0,
		"kubernetes-service_a":      "10.116.43.174",
		"kubernetes-service_b":      "10.116.43.186",
		"kubernetes-service_static": 0,
	}

	for key, value := range want {
		assert.Equal(t, value, ips[key], key)
	}
}

// A band too narrow for every slice places the slices that fit, in order
// from the top, and reports the rest, rather than placing a slice that
// spills below the band's start.
func TestForgeSlicesStayAboveTheOcfBandStart(t *testing.T) {
	ips := map[string]any{"available_0": "10.116.43.230", "available_1": "10.116.43.254"}

	unplaced, err := addForgeSlices(ips, "10.116.32.0/20", "ocf", 1)
	require.NoError(t, err)

	assert.Equal(t, "10.116.43.239", ips["valkey-service_a"])
	assert.NotContains(t, ips, "postgresql-service_a")
	assert.Equal(t, forgeServiceNetworks[1:], unplaced)
}

// With no bootstrap state, the three logical subnets share one range and
// each record keeps one third of the tier's band. The ocfp-1 forge slices
// hang from the end of ocfp-1's own third, never from the end of the whole
// band, which is ocfp-2's third and the compilation network's pool.
func TestFallbackForgeSlicesStayInsideTheirOwnBand(t *testing.T) {
	cfg := &config.Config{Provider: "pve", Network: config.NetworkConfig{CIDR: "10.64.64.0/22"}} //nolint:exhaustruct
	p := NewPVEVaultProvider(cfg, newFakeSafe(), "test-bloc")

	reserved, err := p.finalizeFallbackReserved(cfg.Network.CIDR, "ocf", 1)
	require.NoError(t, err)

	bandStart, okStart := vaultIPToUint32(reserved["available_0"].(string))
	bandEnd, okEnd := vaultIPToUint32(reserved["available_1"].(string))
	require.True(t, okStart && okEnd)

	placed := 0

	for _, network := range forgeServiceNetworks {
		lowIP, ok := reserved[network+"_a"].(string)
		if !ok {
			continue
		}

		low, _ := vaultIPToUint32(lowIP)
		high, _ := vaultIPToUint32(reserved[network+"_b"].(string))

		assert.GreaterOrEqual(t, low, bandStart, network)
		assert.LessOrEqual(t, high, bandEnd, network)

		placed++
	}

	assert.Equal(t, len(forgeServiceNetworks), placed)
	assert.Equal(t, "10.64.66.198", reserved["valkey-service_b"])
}

// A /25 ocf band, the narrowest the wide strategy accepts, still holds the
// valkey and postgresql slices it held before the other forges joined
// them, so adding forges never takes a slice away from a narrow bloc.
func TestForgeSlicesKeepValkeyAndPostgresqlOnANarrowBand(t *testing.T) {
	ocf, err := reservedIPsForSubnet("10.0.1.0/25", "ocf", 1, &config.Config{}, logger.Get())
	require.NoError(t, err)

	assert.Equal(t, "10.0.1.111", ocf["valkey-service_a"])
	assert.Equal(t, "10.0.1.98", ocf["postgresql-service_a"])
	assert.NotContains(t, ocf, "redis-service_a")
}
