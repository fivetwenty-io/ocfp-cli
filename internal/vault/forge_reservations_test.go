package vault

import (
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ocfSubnetOneRecord is the ocf tier's ocfp-1 reserved-ips record populate
// derives for cidr, without the keys of the forges named in drop, which is
// what a bloc populated before those forges joined the table holds.
func ocfSubnetOneRecord(t *testing.T, cidr string, drop ...string) map[string]any {
	t.Helper()

	record, err := reservedIPsForSubnet(cidr, "ocf", 1, &config.Config{}, logger.Get())
	require.NoError(t, err)

	for _, network := range drop {
		delete(record, network+"_a")
		delete(record, network+"_b")
		delete(record, network+"_static")
	}

	return record
}

// A record written before the other forges joined valkey and postgresql
// gets exactly the keys populate would derive for the four it lacks, and
// none for the two it holds.
func TestForgeReservationsAddOnlyTheMissingForges(t *testing.T) {
	full := ocfSubnetOneRecord(t, "10.116.24.0/22")
	record := ocfSubnetOneRecord(t, "10.116.24.0/22", forgeServiceNetworks[2:]...)

	plan, err := ForgeReservations(record)
	require.NoError(t, err)
	assert.Empty(t, plan.Unplaced)

	want := map[string]any{}

	for _, network := range forgeServiceNetworks[2:] {
		for _, suffix := range []string{"_a", "_b", "_static"} {
			want[network+suffix] = full[network+suffix]
		}
	}

	assert.Equal(t, want, plan.Add)
	assert.Equal(t, "10.116.27.174", plan.Add["kubernetes-service_a"])
}

// A record with no forge keys at all, as a bloc populated before any forge
// range existed holds, gets all six.
func TestForgeReservationsFillARecordWithNone(t *testing.T) {
	record := ocfSubnetOneRecord(t, "10.116.24.0/22", forgeServiceNetworks...)

	plan, err := ForgeReservations(record)
	require.NoError(t, err)

	assert.Len(t, plan.Add, 3*len(forgeServiceNetworks))
	assert.Equal(t, "10.116.27.239", plan.Add["valkey-service_a"])
	assert.Equal(t, "10.116.27.251", plan.Add["valkey-service_b"])
	assert.Equal(t, "10.116.27.226", plan.Add["postgresql-service_a"])
	assert.Equal(t, "10.116.27.238", plan.Add["postgresql-service_b"])
}

// A record that holds every forge range asks for nothing, so running the
// step again writes nothing.
func TestForgeReservationsAddNothingToACompleteRecord(t *testing.T) {
	plan, err := ForgeReservations(ocfSubnetOneRecord(t, "10.116.24.0/22"))
	require.NoError(t, err)

	assert.Empty(t, plan.Add)
	assert.Empty(t, plan.Unplaced)
}

// A forge range an operator recorded by hand stays where it is, and a
// hand-written range with no _static key gets _static=0, without which
// Genesis would hand the range out as statics rather than as the forge's
// dynamic pool.
func TestForgeReservationsKeepARecordedRange(t *testing.T) {
	record := ocfSubnetOneRecord(t, "10.116.24.0/22", forgeServiceNetworks...)
	record["valkey-service_a"] = "10.116.26.9"
	record["valkey-service_b"] = "10.116.26.21"

	plan, err := ForgeReservations(record)
	require.NoError(t, err)

	assert.NotContains(t, plan.Add, "valkey-service_a")
	assert.NotContains(t, plan.Add, "valkey-service_b")
	assert.Equal(t, 0, plan.Add["valkey-service_static"])
	assert.Equal(t, "10.116.27.226", plan.Add["postgresql-service_a"])
}

// A new range that would share an address with a range or address the
// record already holds is refused, rather than written over it, and the
// refusal names the keys but no address.
func TestForgeReservationsRefuseAnOverlap(t *testing.T) {
	record := ocfSubnetOneRecord(t, "10.116.24.0/22", forgeServiceNetworks[2:]...)
	record["valkey-service_a"] = "10.116.27.200"
	record["valkey-service_b"] = "10.116.27.215"

	_, err := ForgeReservations(record)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrForgeRangeConflict)
	assert.Contains(t, err.Error(), "redis-service")
	assert.Contains(t, err.Error(), "valkey-service")
	assert.NotContains(t, err.Error(), "10.116.", "the error names an address")

	record = ocfSubnetOneRecord(t, "10.116.24.0/22", forgeServiceNetworks[2:]...)
	record["ocfp_ui_ip"] = "10.116.27.220"

	_, err = ForgeReservations(record)
	require.ErrorIs(t, err, ErrForgeRangeConflict)
	assert.Contains(t, err.Error(), "ocfp_ui_ip")
}

// Half of a range, an _a with no _b or the reverse, is refused, since
// Genesis cannot read it and the step cannot tell which half is right.
func TestForgeReservationsRefuseHalfARange(t *testing.T) {
	record := ocfSubnetOneRecord(t, "10.116.24.0/22")
	delete(record, "mariadb-service_b")

	_, err := ForgeReservations(record)
	require.ErrorIs(t, err, ErrForgeRangeConflict)
	assert.Contains(t, err.Error(), "mariadb-service")
}

// A band too narrow for every slice reports the forges it has no room for,
// and adds the ones that fit.
func TestForgeReservationsReportTheForgesWithNoRoom(t *testing.T) {
	record := ocfSubnetOneRecord(t, "10.0.1.0/25", forgeServiceNetworks...)

	plan, err := ForgeReservations(record)
	require.NoError(t, err)

	assert.Equal(t, "10.0.1.111", plan.Add["valkey-service_a"])
	assert.Equal(t, "10.0.1.98", plan.Add["postgresql-service_a"])
	assert.Equal(t, forgeServiceNetworks[2:], plan.Unplaced)
}

// A record with no available band has nowhere to place a range, so every
// forge it lacks is reported with no room.
func TestForgeReservationsWithNoBand(t *testing.T) {
	plan, err := ForgeReservations(map[string]any{"bosh_ip": "10.0.0.4"})
	require.NoError(t, err)

	assert.Empty(t, plan.Add)
	assert.Equal(t, forgeServiceNetworks, plan.Unplaced)
}

// ForgeServiceNetwork names a forge feature's service network, and knows
// only the forges the table holds.
func TestForgeServiceNetwork(t *testing.T) {
	network, ok := ForgeServiceNetwork("postgresql")
	assert.True(t, ok)
	assert.Equal(t, "postgresql-service", network)

	_, ok = ForgeServiceNetwork("cf-haproxy-ca")
	assert.False(t, ok)
}
