package vault

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ErrForgeRangeConflict is a forge range that cannot be written to the ocf
// tier's ocfp-1 reserved-ips: the new range would share an address with a
// range or address the record already holds, or the record holds only one
// of a forge's two markers.
var ErrForgeRangeConflict = errors.New("forge range conflicts with the reserved-ips record")

// ForgePlan is what the ocf tier's ocfp-1 reserved-ips record needs so that
// every forge service network has a range.
type ForgePlan struct {
	// Add holds the keys the record lacks, with the values populate would
	// derive for them. Writing them changes no key the record holds.
	Add map[string]any

	// Unplaced lists the forge networks that have no range in the record
	// and no room for one in its available band, in table order.
	Unplaced []string
}

// ForgeServiceNetwork returns the service network of a Blacksmith forge
// feature, such as postgresql-service for postgresql, and whether the
// feature is a forge the reserved-ips table places a range for.
func ForgeServiceNetwork(feature string) (string, bool) {
	network := feature + "-service"

	return network, slices.Contains(forgeServiceNetworks, network)
}

// ForgeReservations works out what the ocf tier's ocfp-1 reserved-ips record
// lacks for the forge service networks. A forge whose _a and _b markers
// the record holds keeps them, whatever addresses they name, because a
// recorded range never moves. A forge with neither marker gets the slice
// populate derives for it from the record's own available band, and every
// forge range gets _static=0 when the record has no _static key for it.
//
// It returns ErrForgeRangeConflict, naming the keys but no address, when
// the record holds one marker of a forge without the other, or when a new
// range would share an address with a range or an address the record
// already holds.
func ForgeReservations(record map[string]any) (ForgePlan, error) {
	plan := ForgePlan{Add: map[string]any{}, Unplaced: nil}

	var derived map[string]any

	bandStart, bandEnd, banded := lastAvailableRange(record)
	if banded && bandStart <= bandEnd {
		derived, _ = placeForgeSlices(bandStart, bandEnd)
	}

	occupied := occupiedRanges(record)

	for _, network := range forgeServiceNetworks {
		_, hasA := record[network+"_a"]
		_, hasB := record[network+"_b"]

		if hasA != hasB {
			return ForgePlan{}, fmt.Errorf("%w: it holds only one of %s_a and %s_b", ErrForgeRangeConflict, network, network)
		}

		if !hasA {
			lowIP, ok := derived[network+"_a"].(string)
			if !ok {
				plan.Unplaced = append(plan.Unplaced, network)

				continue
			}

			highIP, _ := derived[network+"_b"].(string)
			low, _ := vaultIPToUint32(lowIP)
			high, _ := vaultIPToUint32(highIP)

			if key, clash := overlapping(occupied, low+1, high-1); clash {
				return ForgePlan{}, fmt.Errorf("%w: the %s range would share addresses with %s",
					ErrForgeRangeConflict, network, key)
			}

			plan.Add[network+"_a"] = lowIP
			plan.Add[network+"_b"] = highIP
			occupied = append(occupied, occupiedRange{key: network, low: low + 1, high: high - 1})
		}

		if _, ok := record[network+"_static"]; !ok {
			plan.Add[network+"_static"] = 0
		}
	}

	return plan, nil
}

// occupiedRange is the addresses one key or marker pair of a reserved-ips
// record holds, from low to high inclusive.
type occupiedRange struct {
	key       string
	low, high uint32
}

// occupiedRanges lists every address a reserved-ips record hands to
// something: the inside of each <name>_a/<name>_b pair, which Genesis reads
// as an exclusive range, and each other key that holds an address, such as
// bosh_ip. The available_N and reserved_N pairs describe the band rather
// than claim it, so they are left out. The list is in key order, so an
// error that names the first overlap always names the same key.
func occupiedRanges(record map[string]any) []occupiedRange {
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	var out []occupiedRange

	for _, key := range keys {
		if strings.HasPrefix(key, "available_") || strings.HasPrefix(key, "reserved_") || strings.HasSuffix(key, "_b") {
			continue
		}

		value, ok := record[key].(string)
		if !ok {
			continue
		}

		addr, ok := vaultIPToUint32(value)
		if !ok {
			continue
		}

		if name, isA := strings.CutSuffix(key, "_a"); isA {
			highIP, _ := record[name+"_b"].(string)

			high, ok := vaultIPToUint32(highIP)
			if !ok || high < addr+2 {
				continue
			}

			out = append(out, occupiedRange{key: name, low: addr + 1, high: high - 1})

			continue
		}

		out = append(out, occupiedRange{key: key, low: addr, high: addr})
	}

	return out
}

// overlapping returns the first of occupied that shares an address with
// low-high.
func overlapping(occupied []occupiedRange, low, high uint32) (string, bool) {
	for _, r := range occupied {
		if r.low <= high && low <= r.high {
			return r.key, true
		}
	}

	return "", false
}
