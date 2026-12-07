package preingestion

import "sort"

// Values is FirmwareConfigSnapshot::values, for the Forge API handlers that
// list the effective firmware catalog
// (crates/api-core/src/handlers/firmware.rs). Core iterates a HashMap, so
// its order is unspecified; this returns the entries in key order.
func (s *FirmwareConfigSnapshot) Values() []*Firmware {
	keys := make([]string, 0, len(s.data))
	for key := range s.data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]*Firmware, 0, len(keys))
	for _, key := range keys {
		out = append(out, s.data[key])
	}
	return out
}
