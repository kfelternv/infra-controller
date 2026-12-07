package machinedb

import (
	"context"
	"sync"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// managedHostsCompactQuery is `with_instances(queries::MANAGED_HOSTS_COMPACT)`
// (managed_host.rs:299, queries.rs:67): the compact managed host template
// with its comment and blank lines dropped, wrapped with the instance join.
var managedHostsCompactQuery = sync.OnceValue(func() string {
	return withInstances(replaceSQL(mustSQL("managed_hosts_compact.sql.template"), func(line string) (string, bool) {
		return line, true
	}))
})

// LoadCompactByHostIDs is managed_host::load_compact_by_host_ids
// (managed_host.rs:293): compact snapshots of hostIDs for the allocation and
// health rules, with instance data, keyed by host id. Missing hosts are
// omitted. Core derives each snapshot's aggregate health here; the caller
// does that with ManagedHostStateSnapshot.DeriveAggregateHealth, which needs
// the build version and the clock.
func LoadCompactByHostIDs(ctx context.Context, q Querier, hostIDs []machinemodel.HostMachineID) (map[machinemodel.HostMachineID]*machinemodel.ManagedHostStateSnapshot, error) {
	const op = "managed_host::load_compact_by_host_ids"
	// The singleton form is much faster, as in load_by_machine_ids.
	b := newQueryBuilder(managedHostsCompactQuery())
	if len(hostIDs) == 1 {
		b.push(" WHERE m.id = ").pushBind(hostIDs[0].String())
	} else {
		b.push(" WHERE m.id = ANY(").pushBind(idStrings(hostIDs)).push(")")
	}
	snapshots, err := querySnapshots(ctx, q, op, b.sql.String(), b.args...)
	if err != nil {
		return nil, err
	}
	out := make(map[machinemodel.HostMachineID]*machinemodel.ManagedHostStateSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		out[machinemodel.HostMachineID{MachineID: snapshot.HostSnapshot.ID}] = snapshot
	}
	return out, nil
}
