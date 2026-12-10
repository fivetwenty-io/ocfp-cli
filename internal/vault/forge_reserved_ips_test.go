package vault

import (
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The forge networks Blacksmith's kit generates (valkey-service and
// postgresql-service) read marker keys from the ocf tier's ocfp-1
// reserved-ips. Each forge gets an 11-address dynamic slice at the tail of
// the subnet, bounded by exclusive _a/_b markers, with _static set to 0 so
// the slice is a dynamic pool.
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
		assert.NotContains(t, got, "postgresql-service_a", "%s subnet %d", tc.envType, tc.num)
		assert.NotContains(t, got, "valkey-service_a", "%s subnet %d", tc.envType, tc.num)
	}
}
