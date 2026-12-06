package machinedb

import (
	"context"
	"database/sql"
	"errors"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// LoadSnapshotOptions is model::machine::LoadSnapshotOptions without
// host_health_config: Core derives ManagedHostStateSnapshot.aggregate_health
// from it after loading (derive_aggregate_health), which is not ported, so
// snapshots loaded here have a nil AggregateHealth.
type LoadSnapshotOptions struct {
	IncludeHistory      bool
	IncludeInstanceData bool
}

// LoadedSnapshot is a loaded managed host snapshot and the hardware info
// scope it was loaded with (ManagedHostStateSnapshot.hardware_info_scope).
type LoadedSnapshot struct {
	*machinemodel.ManagedHostStateSnapshot
	HardwareInfoScope HardwareInfoScope
}

// querySnapshots runs a managed host snapshot query and decodes its rows
// the way `FromRow for ManagedHostStateSnapshot` does.
func querySnapshots(ctx context.Context, q Querier, op, query string, args ...any) ([]*machinemodel.ManagedHostStateSnapshot, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, queryErr(op, err)
	}
	var (
		// Scanned as []byte so each row gets its own copy: the decoded
		// snapshot keeps raw JSON sub-documents.
		host, dpus, overrides, instance, selectors []byte
		discard                                    sql.RawBytes
		dest                                       = make([]any, len(columns))
		seen                                       = map[string]bool{}
	)
	for i, name := range columns {
		seen[name] = true
		switch name {
		case "host_snapshot":
			dest[i] = &host
		case "dpu_snapshots":
			dest[i] = &dpus
		case "rack_health_overrides":
			dest[i] = &overrides
		case "instance":
			dest[i] = &instance
		case "service_vpc_chain_selectors":
			dest[i] = &selectors
		default:
			dest[i] = &discard
		}
	}
	for _, required := range []string{"host_snapshot", "dpu_snapshots", "rack_health_overrides"} {
		if !seen[required] {
			return nil, queryErr(op, &machinemodel.ColumnDecodeError{Index: required, Err: errors.New("no column found for name")})
		}
	}
	var out []*machinemodel.ManagedHostStateSnapshot
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, queryErr(op, err)
		}
		snapshot, err := machinemodel.DecodeManagedHostStateSnapshot(host, dpus, overrides, instance, selectors)
		if err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, snapshot)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// LoadSnapshot is managed_host::load_snapshot (managed_host.rs:42): the
// snapshot of the managed host that machineID (a host or one of its DPUs)
// belongs to, nil if there is none.
func LoadSnapshot(ctx context.Context, q Querier, machineID machinemodel.MachineID, options LoadSnapshotOptions) (*machinemodel.ManagedHostStateSnapshot, error) {
	loaded, err := LoadSnapshotWithHardwareInfoScope(ctx, q, machineID, options, HardwareInfoFull)
	if err != nil || loaded == nil {
		return nil, err
	}
	return loaded.ManagedHostStateSnapshot, nil
}

// LoadSnapshotWithHardwareInfoScope is
// managed_host::load_snapshot_with_hardware_info_scope (managed_host.rs:53).
// With HardwareInfoWithoutComponents the query strips the component lists
// from discovery_data.Info; Machine.HardwareInfo is then that reduced JSON.
func LoadSnapshotWithHardwareInfoScope(ctx context.Context, q Querier, machineID machinemodel.MachineID, options LoadSnapshotOptions, scope HardwareInfoScope) (*LoadedSnapshot, error) {
	snapshots, err := loadByMachineIDs(ctx, q, []machinemodel.MachineID{machineID}, options, scope)
	if err != nil {
		return nil, err
	}
	snapshot, ok := snapshots[machineID]
	if !ok {
		return nil, nil
	}
	return &LoadedSnapshot{ManagedHostStateSnapshot: snapshot, HardwareInfoScope: scope}, nil
}

// LoadAll is managed_host::load_all (managed_host.rs:72).
func LoadAll(ctx context.Context, q Querier, options LoadSnapshotOptions) ([]*machinemodel.ManagedHostStateSnapshot, error) {
	b := newQueryBuilder(managedHostSnapshotsQuery(options, HardwareInfoFull))
	b.push(" WHERE NOT starts_with(m.id, ").pushBind(machinemodel.MachineTypeDpu.IDPrefix()).push(")")
	return querySnapshots(ctx, q, "managed_host::load_all", b.sql.String(), b.args...)
}

// LoadHostIDs is managed_host::load_host_ids (managed_host.rs:92): the ids
// of all machines that are not DPUs, predicted hosts included.
func LoadHostIDs(ctx context.Context, q Querier) ([]machinemodel.HostMachineID, error) {
	const op = "managed_host::load_host_ids"
	rows, err := q.QueryContext(ctx, sqlLoadHostIDs, machinemodel.MachineTypeDpu.IDPrefix())
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []machinemodel.HostMachineID
	for rows.Next() {
		var id machinemodel.HostMachineID
		if err := rows.Scan(&id); err != nil {
			return nil, queryErr(op, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// LoadByMachineIDs is managed_host::load_by_machine_ids
// (managed_host.rs:126): snapshots keyed by the requested ids. A requested
// DPU id maps to its host's snapshot; ids without a managed host are
// absent. A host and its DPUs requested together share one snapshot value.
func LoadByMachineIDs(ctx context.Context, q Querier, requested []machinemodel.MachineID, options LoadSnapshotOptions) (map[machinemodel.MachineID]*machinemodel.ManagedHostStateSnapshot, error) {
	return loadByMachineIDs(ctx, q, requested, options, HardwareInfoFull)
}

func loadByMachineIDs(ctx context.Context, q Querier, requested []machinemodel.MachineID, options LoadSnapshotOptions, scope HardwareInfoScope) (map[machinemodel.MachineID]*machinemodel.ManagedHostStateSnapshot, error) {
	const op = "managed_host::load_by_machine_ids"
	var (
		requestedDpuIDs  []machinemodel.DpuMachineID
		requestedHostIDs []machinemodel.HostMachineID
		seen             = map[machinemodel.MachineID]bool{}
	)
	for _, id := range requested {
		if len(requested) > 1 {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		if id.IsDpu() {
			requestedDpuIDs = append(requestedDpuIDs, machinemodel.DpuMachineID{MachineID: id})
		} else {
			requestedHostIDs = append(requestedHostIDs, machinemodel.HostMachineID{MachineID: id})
		}
	}

	hostIDs := requestedHostIDs
	if len(requestedDpuIDs) > 0 {
		associations, err := LoadDpuHostAssociations(ctx, q, requestedDpuIDs)
		if err != nil {
			return nil, err
		}
		unique := map[machinemodel.HostMachineID]bool{}
		hostIDs = nil
		for _, id := range append(append([]machinemodel.HostMachineID(nil), requestedHostIDs...), associations.HostMachineIDs()...) {
			if !unique[id] {
				unique[id] = true
				hostIDs = append(hostIDs, id)
			}
		}
	}

	b := newQueryBuilder(managedHostSnapshotsQuery(options, scope))
	if len(hostIDs) == 1 {
		b.push(" WHERE m.id = ").pushBind(hostIDs[0].String())
	} else {
		b.push(" WHERE m.id = ANY(").pushBind(idStrings(hostIDs)).push(")")
	}
	snapshots, err := querySnapshots(ctx, q, op, b.sql.String(), b.args...)
	if err != nil {
		return nil, err
	}

	byHostID := map[machinemodel.MachineID]*machinemodel.ManagedHostStateSnapshot{}
	hostIDByDpuID := map[machinemodel.MachineID]machinemodel.MachineID{}
	for _, snapshot := range snapshots {
		byHostID[snapshot.HostSnapshot.ID] = snapshot
		for _, dpu := range snapshot.DpuSnapshots {
			hostIDByDpuID[dpu.ID] = snapshot.HostSnapshot.ID
		}
	}

	result := make(map[machinemodel.MachineID]*machinemodel.ManagedHostStateSnapshot, len(requested))
	for _, dpuID := range requestedDpuIDs {
		if hostID, ok := hostIDByDpuID[dpuID.MachineID]; ok {
			result[dpuID.MachineID] = byHostID[hostID]
		}
	}
	for _, hostID := range requestedHostIDs {
		if snapshot, ok := byHostID[hostID.MachineID]; ok {
			result[hostID.MachineID] = snapshot
		}
	}
	return result, nil
}
