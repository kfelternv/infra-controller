package core

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/netip"
	"sort"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/resourcepool"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// AdminForceDeleteMachine: handlers::machine::admin_force_delete_machine
// (crates/api-core/src/handlers/machine.rs:924) with force_delete_cleanup_txn
// (:502) and force_delete_bmc_records (:451).
//
// Ported: deleting a host with its DPUs, or a DPU without a host, that has no
// Instance and was not ingested through DPF: the lock order, the
// ForceDeletion transition, the BMC and interface cleanup, the DPU resource
// pool releases on Integrated pools, and the cleanup retry.
//
// Not ported; each answers Unimplemented before anything is written:
//   - a host with an Instance and allow_delete_with_instance: the service VPC
//     endpoint cleanup, handlers::instance::force_delete_instance and the
//     IB/UFM unregistration it runs;
//   - a recorded `force_delete_requires_admin_ack` (only an Instance deletion
//     records one): the wait for the DPUs' Admin-network acknowledgement;
//   - a host with `dpf.used_for_ingestion` and
//     allow_delete_with_orphaned_dpf_crds: the DPF work lock and the
//     dpf_bmc_rotation cleanup. Without the flag Core's own FailedPrecondition
//     applies, because nico-go has no DPF SDK;
//   - delete_bmc_credentials: the credential manager delete, the
//     device_credential_rotation marker and the BMC session flush;
//   - a DPU whose resource pool is bound to a remote provider.
//
// Not ported and skipped with a warning: the Redfish BIOS unlock of the host
// (lockdown_status, set_lockdown, clear_uefi_password, ForceRestart). Core
// treats a BMC it cannot connect to the same way: it logs and continues with
// `initial_lockdown_state = ""` and `machine_unlocked = false`.

// --- db::machine::find_by_query -------------------------------------------------

// fdelFindOptional is `fetch_optional` on a machine snapshot query: the
// first row, if any.
func fdelFindOptional(ctx context.Context, q querier, query string, arg any) (*machinemodel.Machine, error) {
	rows, err := q.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var raw []byte
	if err := rows.Scan(&raw); err != nil {
		return nil, err
	}
	return machinemodel.DecodeMachine(raw)
}

// fdelFindByQuery is machine::find_by_query (api-db machine.rs:944): the
// query is a machine id, else an IP address, else a MAC address, else a
// hostname.
func fdelFindByQuery(ctx context.Context, tx *sql.Tx, query string) (*machinemodel.Machine, error) {
	if id, err := machinemodel.ParseMachineID(query); err == nil {
		return machinedb.FindOne(ctx, tx, id, machinedb.MachineSearchConfig{})
	}
	base := machinedb.JSONMachineSnapshotQuery()
	if ip, ok := parseIP(query); ok {
		// find_by_ip (:636)
		return fdelFindOptional(ctx, tx, base+`
                WHERE m.id = ANY(ARRAY(
                    SELECT mi.machine_id FROM machine_interfaces mi
                    INNER JOIN machine_interface_addresses mia ON mia.interface_id = mi.id
                    WHERE mia.address = $1::inet
                    AND mi.interface_type != 'Bmc'
                    AND mi.machine_id IS NOT NULL))`, ip.String())
	}
	if m, err := parseMAC(query); err == nil {
		// find_by_mac_address (:862)
		return fdelFindOptional(ctx, tx, base+" WHERE m.id = ANY(ARRAY(SELECT mi.machine_id FROM machine_interfaces mi WHERE mi.mac_address = $1::macaddr AND mi.interface_type != 'Bmc' AND mi.machine_id IS NOT NULL))", m.String())
	}
	// find_by_hostname (:842)
	return fdelFindOptional(ctx, tx, base+" WHERE m.id = ANY(ARRAY(SELECT mi.machine_id FROM machine_interfaces mi WHERE mi.hostname = $1 AND mi.interface_type != 'Bmc' AND mi.machine_id IS NOT NULL))", query)
}

// fdelFindInstanceID is instance::find_id_by_machine_id (api-db
// instance.rs:558).
func fdelFindInstanceID(ctx context.Context, q querier, machineID machinemodel.MachineID) (*string, error) {
	var id string
	err := q.QueryRowContext(ctx, "SELECT id from instances WHERE machine_id = $1", machineID.String()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// fdelRecordAdminAckRequirement is
// machine::record_force_delete_admin_ack_requirement (api-db machine.rs:4657).
func fdelRecordAdminAckRequirement(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID, requiresAdminAck bool) (bool, error) {
	var recorded sql.NullBool
	if err := tx.QueryRowContext(ctx, "SELECT force_delete_requires_admin_ack FROM machines WHERE id = $1", machineID.String()).Scan(&recorded); err != nil {
		return false, err
	}
	if recorded.Valid && (recorded.Bool || !requiresAdminAck) {
		return recorded.Bool, nil
	}
	var out bool
	err := tx.QueryRowContext(ctx, `UPDATE machines SET force_delete_requires_admin_ack = $2 WHERE id = $1
                 RETURNING force_delete_requires_admin_ack`, machineID.String(), requiresAdminAck).Scan(&out)
	return out, err
}

// fdelLockForceDeleting is MachineCreationIdentity::lock_force_deleting
// (api-db machine/creation_identity.rs:94): lock the captured row for the
// final cleanup. false is a missing or replacement row.
func fdelLockForceDeleting(ctx context.Context, tx *sql.Tx, identity machinedb.MachineCreationIdentity, machineID machinemodel.MachineID) (bool, error) {
	forceDeletion, err := machinemodel.Marshal(machinemodel.ManagedHostState(machinemodel.ManagedHostStateForceDeletion{}))
	if err != nil {
		return false, err
	}
	var (
		created       time.Time
		forceDeleting bool
	)
	err = tx.QueryRowContext(ctx, "SELECT created, controller_state = $2::jsonb FROM machines WHERE id = $1 FOR UPDATE",
		machineID.String(), string(forceDeletion)).Scan(&created, &forceDeleting)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, discDbErr(err)
	}
	if identity.Created == nil || !identity.Created.Equal(created) {
		return false, nil
	}
	if !forceDeleting {
		return false, failedPrecondition("machine %s is not marked for force deletion", machineID)
	}
	return true, nil
}

func fdelIsForceDeletion(m *machinemodel.Machine) bool {
	_, ok := m.State.Value.(machinemodel.ManagedHostStateForceDeletion)
	return ok
}

// --- the handler ----------------------------------------------------------------

// fdelMachineView is the MachineView of force_delete_cleanup_txn: what the
// cleanup reads of a captured host or DPU.
type fdelMachineView struct {
	id         machinemodel.MachineID
	bmc        machinemodel.BmcInfo
	interfaces []machinemodel.MachineInterfaceSnapshot
}

func fdelView(m *machinemodel.Machine) fdelMachineView {
	return fdelMachineView{id: m.ID, bmc: m.Row.BmcInfo, interfaces: m.Row.Interfaces}
}

func (v fdelMachineView) bmcIP() (netip.Addr, bool) {
	if v.bmc.IP == nil {
		return netip.Addr{}, false
	}
	return v.bmc.IP.Addr, true
}

func (v fdelMachineView) capturedInterface(id string) bool {
	for _, i := range v.interfaces {
		if i.ID.String() == id {
			return true
		}
	}
	return false
}

// fdelMaxCleanupAttempts is MAX_CLEANUP_ATTEMPTS.
const fdelMaxCleanupAttempts = 5

// AdminForceDeleteMachine is handlers::machine::admin_force_delete_machine
// (machine.rs:924). See the top of this file for what is ported.
func (s *Server) AdminForceDeleteMachine(ctx context.Context, req *pb.AdminForceDeleteMachineRequest) (*pb.AdminForceDeleteMachineResponse, error) {
	query := req.GetHostQuery()
	if req.GetReleasePreservedAddresses() && !req.GetDeleteInterfaces() && !req.GetDeleteBmcInterfaces() {
		return nil, invalidArg("force delete with release_preserved_addresses requires either delete_interfaces or delete_bmc_interfaces to be specified")
	}

	response := &pb.AdminForceDeleteMachineResponse{AllDone: true}

	var (
		found       bool
		hostMachine *machinemodel.Machine
		dpuMachines []*machinemodel.Machine
		identities  = map[machinemodel.MachineID]machinedb.MachineCreationIdentity{}
	)
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// Serialize with routing-policy writers and other force-delete calls.
		if err := seedLockChecks(ctx, tx); err != nil {
			return err
		}
		machine, err := fdelFindByQuery(ctx, tx, query)
		if err != nil {
			return machineStatus(err)
		}
		if machine == nil {
			// Already deleted: nothing to do, and that is a success.
			return nil
		}
		found = true
		slog.Info("Admin force-delete machine request", "query", query, "machine_id", machine.ID.String())

		if machine.Row.InstanceTypeID != nil && !req.GetAllowDeleteWithInstanceType() {
			return failedPrecondition("association with instance type must be removed before deleting machine %s", machine.ID)
		}

		if dpuID, err := machine.ID.AsDpu(); err == nil {
			host, err := machinedb.FindHostByDpuMachineID(ctx, tx, dpuID)
			if err != nil {
				return machineStatus(err)
			}
			if host != nil {
				hostID, err := host.ID.AsHost()
				if err != nil {
					return internalf("invalid host machine: %s", err)
				}
				// All DPUs attached to this host, in case there are more than one.
				if dpuMachines, err = machinedb.FindDpusByHostMachineID(ctx, tx, hostID); err != nil {
					return machineStatus(err)
				}
				hostMachine = host
			} else {
				dpuMachines = []*machinemodel.Machine{machine}
			}
		} else {
			hostID, err := machine.ID.AsHost()
			if err != nil {
				return internalf("invalid host machine: %s", err)
			}
			if dpuMachines, err = machinedb.FindDpusByHostMachineID(ctx, tx, hostID); err != nil {
				return machineStatus(err)
			}
			hostMachine = machine
		}

		if hostMachine != nil {
			hostID := hostMachine.ID
			locked, err := machinedb.FindOne(ctx, tx, hostID, machinedb.MachineSearchConfig{ForUpdate: true})
			if err != nil {
				return machineStatus(err)
			}
			if locked == nil {
				return notFound("Machine", hostID.String())
			}
			hostMachine = locked

			if hostMachine.Row.InstanceTypeID != nil && !req.GetAllowDeleteWithInstanceType() {
				return failedPrecondition("association with instance type must be removed before deleting machine %s", hostMachine.ID)
			}
			instanceID, err := fdelFindInstanceID(ctx, tx, hostMachine.ID)
			if err != nil {
				return dbErr(err)
			}
			if instanceID != nil && !req.GetAllowDeleteWithInstance() {
				return failedPrecondition("attached instance must be removed before deleting machine %s", hostMachine.ID)
			}
			if instanceID != nil {
				return unimplemented("AdminForceDeleteMachine: machine %s has instance %s attached; instance force deletion "+
					"(service VPC endpoint cleanup, handlers::instance::force_delete_instance, IB/UFM unregistration) is not ported",
					hostMachine.ID, *instanceID)
			}
		}

		if req.GetDeleteBmcCredentials() {
			return unimplemented("AdminForceDeleteMachine: delete_bmc_credentials " +
				"(handlers::credential::delete_bmc_root_credentials_by_mac) is not ported")
		}

		if hostMachine != nil {
			response.ManagedHostMachineId = hostMachine.ID.String()
			if len(hostMachine.Row.Interfaces) > 0 {
				response.ManagedHostMachineInterfaceId = hostMachine.Row.Interfaces[0].ID.String()
			}
			if ip := hostMachine.Row.BmcInfo.IP; ip != nil {
				response.ManagedHostBmcIp = ip.Addr.String()
			}
		}
		if len(dpuMachines) > 0 {
			for _, dpu := range dpuMachines {
				response.DpuMachineIds = append(response.DpuMachineIds, dpu.ID.String())
				for _, i := range dpu.Row.Interfaces {
					response.DpuMachineInterfaceIds = append(response.DpuMachineInterfaceIds, i.ID.String())
				}
			}
			// deprecated fields:
			response.DpuMachineId = dpuMachines[0].ID.String()
			if len(response.DpuMachineInterfaceIds) > 0 {
				response.DpuMachineInterfaceId = response.DpuMachineInterfaceIds[0]
			}
			if ip := dpuMachines[0].Row.BmcInfo.IP; ip != nil {
				response.DpuBmcIp = ip.Addr.String()
			}
		}

		// `api.dpf_sdk.is_none()` always holds: nico-go has no DPF SDK.
		if hostMachine != nil && hostMachine.Row.Dpf.UsedForIngestion {
			if !req.GetAllowDeleteWithOrphanedDpfCrds() {
				return failedPrecondition("failed force-delete host %s: DPF was used for ingestion "+
					"but DPF is not configured. use "+
					"--allow-delete-with-orphaned-dpf-crds to proceed, "+
					"though this will require manual cleanup of DPF CRDs", hostMachine.ID)
			}
			return unimplemented("AdminForceDeleteMachine: host %s was ingested through DPF; the DPF work lock and "+
				"dpf_bmc_rotation cleanup of a force deletion are not ported", hostMachine.ID)
		}

		captured := []*machinemodel.Machine{}
		if hostMachine != nil {
			captured = append(captured, hostMachine)
		}
		captured = append(captured, dpuMachines...)
		for _, m := range captured {
			identity, err := machinedb.CaptureMachineCreationIdentity(ctx, tx, m.ID)
			if err != nil {
				return machineStatus(err)
			}
			identities[m.ID] = identity
		}

		// So far only state was inspected; the deletion starts here.
		if hostMachine != nil {
			if !fdelIsForceDeletion(hostMachine) {
				locked, err := machinedb.TryLockMachineStateHistory(ctx, tx, hostMachine.ID)
				if err != nil {
					return machineStatus(err)
				}
				if !locked {
					return failedPrecondition("machine state history is busy; retry force deletion")
				}
				if err := machinedb.Advance(ctx, tx, hostMachine, machinemodel.ManagedHostStateForceDeletion{}, nil); err != nil {
					return machineStatus(err)
				}
			} else {
				locked, err := machinedb.FindOne(ctx, tx, hostMachine.ID, machinedb.MachineSearchConfig{ForUpdate: true})
				if err != nil {
					return machineStatus(err)
				}
				if locked == nil {
					return notFound("machine", hostMachine.ID.String())
				}
			}
			instanceID, err := fdelFindInstanceID(ctx, tx, hostMachine.ID)
			if err != nil {
				return dbErr(err)
			}
			if instanceID != nil {
				return unimplemented("AdminForceDeleteMachine: machine %s has instance %s attached; instance force deletion is not ported",
					hostMachine.ID, *instanceID)
			}
			// `request.wait_for_instance_dpu && instance_id.is_some()` is
			// false without an Instance; a recorded true survives.
			requiresAdminAck, err := fdelRecordAdminAckRequirement(ctx, tx, hostMachine.ID, false)
			if err != nil {
				return dbErr(err)
			}
			if requiresAdminAck {
				return unimplemented("AdminForceDeleteMachine: machine %s has a recorded force_delete_requires_admin_ack; "+
					"waiting for the DPU Admin-network acknowledgement is not ported", hostMachine.ID)
			}
		}
		for _, dpu := range dpuMachines {
			if !fdelIsForceDeletion(dpu) {
				if err := machinedb.Advance(ctx, tx, dpu, machinemodel.ManagedHostStateForceDeletion{}, nil); err != nil {
					return machineStatus(err)
				}
			}
		}

		// ForceDeletion bypasses the controller's provisioning-exit cleanup.
		var bmcMacs []nettype.MAC
		for _, m := range captured {
			if m.Row.BmcInfo.Mac != nil {
				bmcMacs = append(bmcMacs, nettype.MAC(*m.Row.BmcInfo.Mac))
			}
		}
		if _, err := exploredb.SuppressionDeleteManyForSource(ctx, tx, bmcMacs, exploredb.SubsystemSiteExplorer, exploredb.SourceDpfProvisioning); err != nil {
			return dbErr(err)
		}
		// Committing makes ForceDeletion visible to other consumers.
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return response, nil
	}

	if hostMachine != nil {
		switch bmc := hostMachine.Row.BmcInfo; {
		case bmc.IP == nil:
			slog.Warn("Failed to unlock host because the BMC IP address is missing", "machine_id", hostMachine.ID.String())
		case bmc.Mac == nil:
			slog.Warn("Failed to unlock host because the BMC MAC address is missing", "machine_id", hostMachine.ID.String())
		default:
			slog.Warn("not ported to nico-go: the Redfish BIOS unlock of admin_force_delete_machine "+
				"(lockdown_status, set_lockdown, clear_uefi_password, ForceRestart). Skipping bios unlock",
				"machine_id", hostMachine.ID.String(), "bmc_ip_address", bmc.IP.Addr.String())
		}
	}

	// Retry the cleanup transaction on deadlock or serialization failure:
	// 50, 100, 200, 400 ms between up to five attempts.
	for attempt := 0; attempt < fdelMaxCleanupAttempts; attempt++ {
		cleanup, err := s.fdelCleanupTxn(ctx, hostMachine, dpuMachines, identities, req)
		if err == nil {
			response.HostBmcInterfaceAssociated = cleanup.HostBmcInterfaceAssociated
			response.HostBmcInterfaceDeleted = cleanup.HostBmcInterfaceDeleted
			response.HostInterfacesDeleted = cleanup.HostInterfacesDeleted
			response.DpuBmcInterfaceAssociated = cleanup.DpuBmcInterfaceAssociated
			response.DpuBmcInterfaceDeleted = cleanup.DpuBmcInterfaceDeleted
			response.DpuInterfacesDeleted = cleanup.DpuInterfacesDeleted
			break
		}
		var sqlState *discSQLStateError
		if !errors.As(err, &sqlState) || (sqlState.sqlstate != "40P01" && sqlState.sqlstate != "40001") || attempt+1 >= fdelMaxCleanupAttempts {
			return nil, err
		}
		delay := time.Duration(50<<attempt) * time.Millisecond
		slog.Warn("force-delete cleanup transaction conflict; retrying",
			"attempt_number", attempt+1, "retry_delay_milliseconds", delay.Milliseconds(),
			"pg_sqlstate", sqlState.sqlstate, "error", err)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return response, nil
}

// --- force_delete_cleanup_txn -----------------------------------------------------

// fdelBmcRecords is force_delete_bmc_records (machine.rs:451): remove the
// discovery records and, when asked, the BMC interface, only while its
// captured identity still belongs to this machine. It reports whether the BMC
// interface was deleted.
func fdelBmcRecords(ctx context.Context, tx *sql.Tx, machine fdelMachineView, deleteBmcInterface, releaseReservedAddresses bool,
	lockedExploredHost *netip.Addr, lockedExploredEndpoints map[netip.Addr]struct{}) (bool, error) {
	address, ok := machine.bmcIP()
	if !ok {
		return false, nil
	}
	iface, err := discFindOptionalForUpdateByIP(ctx, tx, address)
	if err != nil {
		return false, discStatus(coreStatus(err))
	}
	if iface == nil {
		return false, nil
	}
	if machine.bmc.MachineInterfaceID == nil || machine.bmc.MachineInterfaceID.String() != iface.ID ||
		iface.MachineID == nil || *iface.MachineID != machine.id.String() ||
		machine.bmc.Mac == nil || mac(*machine.bmc.Mac) != iface.MAC ||
		iface.InterfaceType != "Bmc" {
		return false, nil
	}

	// An absent discovery row was not locked, so a later insert must survive.
	if lockedExploredHost != nil && *lockedExploredHost == address {
		// explored_managed_host::delete_by_host_bmc_addr
		if _, err := tx.ExecContext(ctx, "DELETE FROM explored_managed_hosts WHERE host_bmc_ip = $1", address); err != nil {
			return false, discDbErr(err)
		}
	}
	if _, locked := lockedExploredEndpoints[address]; locked {
		if err := exploredb.Delete(ctx, tx, address); err != nil {
			return false, discDbErr(err)
		}
	}
	if deleteBmcInterface {
		if err := deleteMachineInterface(ctx, tx, iface.ID, releaseReservedAddresses); err != nil {
			return false, discDbErr(err)
		}
	}
	return deleteBmcInterface, nil
}

// fdelReleaseOwned is the find_owned / release / request_cancellation block
// force_delete_cleanup_txn repeats for the DPU loopback IPs and ASN. what
// names the value in Core's FailedPrecondition text.
func (s *Server) fdelReleaseOwned(ctx context.Context, tx *sql.Tx, pool, slot, what string, dpuID machinemodel.MachineID) error {
	ownerID := dpuID.String()
	owned, err := s.discFindOwned(ctx, tx, pool, discOwnerTypeMachine, ownerID, slot)
	if err != nil {
		return err
	}
	if owned == nil {
		return fdelRequestCancellation(ctx, tx, discOwnerTypeMachine, ownerID, slot)
	}
	// OwnedResource::release (resource-pool owned.rs:156)
	found, err := s.discGetOrLoadBackend(ctx, tx, pool)
	if err != nil {
		return discStatus(err)
	}
	if !found {
		return failedPrecondition("resource pool `%s` has neither a backend binding nor stored values", pool)
	}
	applied, err := resourcepool.Release(ctx, tx, pool, *owned, discOwnerTypeMachine, ownerID)
	if err != nil {
		return discStatus(err)
	}
	if !applied {
		return failedPrecondition("DPU `%s` no longer owns %s `%s`", dpuID, what, *owned)
	}
	return nil
}

// fdelRequestCancellation is ResourcePoolRegistry::request_cancellation
// (resource-pool cleanup.rs:209): mark the owner slot's latest unfinished
// remote request cancelled. Integrated pools keep no such request.
func fdelRequestCancellation(ctx context.Context, tx *sql.Tx, ownerType, ownerID, slot string) error {
	// db::resource_pool::remote::latest_for_owner_slot (remote.rs:191)
	rows, err := queryNamedRows(ctx, tx, `SELECT allocation_id, pool_name, owner_type, owner_id, state,
        created_at, updated_at, integrated_resource_id, value, value_type,
        auto_assign, allocated_at, binding_id, remote_request, result
        FROM resource_pool_allocations
        WHERE binding_id IS NOT NULL AND owner_type = $1
          AND public.digest(owner_id, 'sha256') = public.digest($2::text, 'sha256')
          AND public.digest(remote_request->>'slot', 'sha256') = public.digest($3::text, 'sha256')
          AND owner_id = $2 AND remote_request->>'slot' = $3
        ORDER BY remote_request->'generation' DESC LIMIT 1`, ownerType, ownerID, slot)
	if err != nil {
		return discDbErr(err)
	}
	if len(rows) == 0 {
		return nil
	}
	state, _ := columnText(rows[0]["state"])
	switch state {
	case "attached":
		// RemoteResourcePoolError::NotCurrent
		return failedPrecondition("remote allocation is no longer current")
	case "pending":
		allocationID, _ := columnText(rows[0]["allocation_id"])
		// db::resource_pool::remote::request_cancel (remote.rs:493)
		if _, err := tx.ExecContext(ctx, `UPDATE resource_pool_allocations
        SET state = 'cancel_requested', updated_at = clock_timestamp()
        WHERE allocation_id = $1 AND binding_id IS NOT NULL AND state = 'pending'`, allocationID); err != nil {
			return discDbErr(err)
		}
	}
	return nil
}

// fdelPoolVpcDpuLoopback is model::resource_pool::common::VPC_DPU_LOOPBACK.
const fdelPoolVpcDpuLoopback = "vpc-dpu-lo"

// fdelReleaseVpcDpuLoopbacks is vpc_dpu_loopback::delete_for_dpu with
// `delete_admin_loopback_also` (api-db vpc_dpu_loopback.rs:121) followed by
// release_removed_vpc_dpu_loopbacks (machine-controller handler.rs:11713).
func (s *Server) fdelReleaseVpcDpuLoopbacks(ctx context.Context, tx *sql.Tx, dpuID machinemodel.MachineID) error {
	rows, err := tx.QueryContext(ctx, "DELETE FROM vpc_dpu_loopbacks WHERE TRUE  AND dpu_id= $1  RETURNING dpu_id, vpc_id, loopback_ip", dpuID.String())
	if err != nil {
		return discDbErr(err)
	}
	var loopbacks []netip.Addr
	for rows.Next() {
		var dpu, vpc, ip string
		if err := rows.Scan(&dpu, &vpc, &ip); err != nil {
			rows.Close()
			return discDbErr(err)
		}
		address, err := dbIP(ip)
		if err != nil {
			rows.Close()
			return discDbErr(err)
		}
		loopbacks = append(loopbacks, address)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return discDbErr(err)
	}
	for _, loopback := range loopbacks {
		// ResourcePoolRegistry::release_value (resource-pool owned.rs:337)
		// with IntegratedAllocationOwner::Known: an absent pool and an
		// already free value need no cleanup.
		found, err := s.discGetOrLoadBackend(ctx, tx, fdelPoolVpcDpuLoopback)
		if err != nil {
			return discStatus(err)
		}
		if !found {
			continue
		}
		if _, err := resourcepool.Release(ctx, tx, fdelPoolVpcDpuLoopback, loopback.String(), discOwnerTypeMachine, dpuID.String()); err != nil {
			return discStatus(err)
		}
	}
	return nil
}

// fdelDeleteOwnedInterfaces deletes the machine's locked non-BMC interfaces
// that the request's snapshot captured.
func fdelDeleteOwnedInterfaces(ctx context.Context, tx *sql.Tx, machine fdelMachineView, owned []primifInterface, releaseReservedAddresses bool) error {
	for _, i := range owned {
		if !machine.capturedInterface(i.ID) {
			continue
		}
		// The delete retains each row's boot interface pair in
		// `retained_boot_interfaces`.
		if err := deleteMachineInterface(ctx, tx, i.ID, releaseReservedAddresses); err != nil {
			return discDbErr(err)
		}
	}
	return nil
}

// fdelCleanupTxn is force_delete_cleanup_txn (machine.rs:502): the database
// cleanup of a force deletion, in one transaction. The flags are returned
// only after commit.
func (s *Server) fdelCleanupTxn(ctx context.Context, hostMachine *machinemodel.Machine, dpuMachines []*machinemodel.Machine,
	identities map[machinemodel.MachineID]machinedb.MachineCreationIdentity, req *pb.AdminForceDeleteMachineRequest) (*pb.AdminForceDeleteMachineResponse, error) {
	response := &pb.AdminForceDeleteMachineResponse{}
	// Admission permit before the transaction: waiters on the admin-segment
	// advisory lock queue in memory, not on open pool connections.
	release, err := s.admitAdminLock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	var host *fdelMachineView
	var machines []fdelMachineView
	if hostMachine != nil {
		view := fdelView(hostMachine)
		host = &view
		machines = append(machines, view)
	}
	var dpus []fdelMachineView
	for _, dpu := range dpuMachines {
		dpus = append(dpus, fdelView(dpu))
	}
	machines = append(machines, dpus...)

	err = s.inTx(ctx, func(tx *sql.Tx) error {
		// The admin segments' advisory locks come before any row lock, as in
		// the allocator.
		if err := primifLockAllAdminSegments(ctx, tx); err != nil {
			return discDbErr(err)
		}

		var bmcMacs []nettype.MAC
		for _, m := range machines {
			if m.bmc.Mac != nil {
				bmcMacs = append(bmcMacs, nettype.MAC(*m.bmc.Mac))
			}
		}

		// Underlay MACs are collected before the interface rows are deleted.
		var dhcpSuppressionMacs []nettype.MAC
		if req.GetDeleteBmcSuppressions() {
			ids := make([]string, len(machines))
			for i, m := range machines {
				ids[i] = m.id.String()
			}
			// machine_interface::find_by_machine_ids (machine_interface.rs:791)
			interfaces, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.machine_id=ANY($1)", ids))
			if err != nil {
				return discDbErr(err)
			}
			dhcpSuppressionMacs = append(dhcpSuppressionMacs, bmcMacs...)
			for _, i := range interfaces {
				if i.MachineID != nil && i.InterfaceType != "Bmc" && i.SegType == "underlay" {
					dhcpSuppressionMacs = append(dhcpSuppressionMacs, nettype.MAC(i.MAC))
				}
			}
		}

		// Lock the explored tables in site explorer's write order.
		var lockedExploredHost *netip.Addr
		if host != nil {
			if address, ok := host.bmcIP(); ok {
				// explored_managed_host::lock_by_host_bmc_addr
				locked, err := scanStrings(tx.QueryContext(ctx, "SELECT host_bmc_ip FROM explored_managed_hosts WHERE host_bmc_ip = $1 FOR UPDATE", address))
				if err != nil {
					return discDbErr(err)
				}
				if len(locked) > 0 {
					lockedExploredHost = &address
				}
			}
		}

		var byBmcIP []fdelMachineView
		for _, m := range machines {
			if _, ok := m.bmcIP(); ok {
				byBmcIP = append(byBmcIP, m)
			}
		}
		// Site explorer's pairing order.
		sort.SliceStable(byBmcIP, func(a, b int) bool {
			return byBmcIP[a].bmc.IP.Addr.Compare(byBmcIP[b].bmc.IP.Addr) < 0
		})
		lockedExploredEndpoints := map[netip.Addr]struct{}{}
		for _, m := range byBmcIP {
			address := m.bmc.IP.Addr
			slog.Info("Locking explored endpoint for cleanup", "bmc_ip_address", address.String(), "machine_id", m.id.String())
			// machine_topology::lock_by_machine_id (machine_topology.rs:189)
			if _, err := scanStrings(tx.QueryContext(ctx, "SELECT machine_id FROM machine_topologies WHERE machine_id = $1 FOR UPDATE", m.id.String())); err != nil {
				return discDbErr(err)
			}
			locked, err := exploredb.LockByAddress(ctx, tx, address)
			if err != nil {
				return discDbErr(err)
			}
			if locked {
				lockedExploredEndpoints[address] = struct{}{}
			}
		}

		// Lock the BMC interfaces before the machine guards.
		for _, m := range machines {
			if address, ok := m.bmcIP(); ok {
				if _, err := discFindOptionalForUpdateByIP(ctx, tx, address); err != nil {
					return discStatus(coreStatus(err))
				}
			}
		}

		// Lock the interfaces before the machines, then exclude replacement
		// rows before looking up ownership.
		machineIDs := make([]machinemodel.MachineID, 0, len(identities))
		for id := range identities {
			machineIDs = append(machineIDs, id)
		}
		sort.Slice(machineIDs, func(a, b int) bool { return machineIDs[a].Compare(machineIDs[b]) < 0 })
		idTexts := make([]string, len(machineIDs))
		for i, id := range machineIDs {
			idTexts[i] = id.String()
		}
		// machine_interface::lock_for_machine_cleanup (machine_interface.rs:828)
		if _, err := scanStrings(tx.QueryContext(ctx, `SELECT id FROM machine_interfaces
        WHERE machine_id = ANY($1) OR attached_dpu_machine_id = ANY($1)
        ORDER BY id FOR UPDATE`, idTexts)); err != nil {
			return discDbErr(err)
		}
		current := map[machinemodel.MachineID]bool{}
		for _, id := range machineIDs {
			locked, err := fdelLockForceDeleting(ctx, tx, identities[id], id)
			if err != nil {
				return err
			}
			if locked {
				current[id] = true
			}
		}

		if host != nil {
			_, hasIP := host.bmcIP()
			response.HostBmcInterfaceAssociated = req.GetDeleteBmcInterfaces() && hasIP
			if current[host.id] {
				deleted, err := fdelBmcRecords(ctx, tx, *host, req.GetDeleteBmcInterfaces(), req.GetReleasePreservedAddresses(), lockedExploredHost, lockedExploredEndpoints)
				if err != nil {
					return err
				}
				response.HostBmcInterfaceDeleted = deleted
			}
		}
		for _, dpu := range dpus {
			_, hasIP := dpu.bmcIP()
			response.DpuBmcInterfaceAssociated = response.DpuBmcInterfaceAssociated || (req.GetDeleteBmcInterfaces() && hasIP)
			if current[dpu.id] {
				deleted, err := fdelBmcRecords(ctx, tx, dpu, req.GetDeleteBmcInterfaces(), req.GetReleasePreservedAddresses(), nil, lockedExploredEndpoints)
				if err != nil {
					return err
				}
				response.DpuBmcInterfaceDeleted = response.DpuBmcInterfaceDeleted || deleted
			}
		}

		if host != nil {
			isCurrent := current[host.id]
			// Lock current ownership before force_cleanup clears it.
			var owned []primifInterface
			if req.GetDeleteInterfaces() && isCurrent {
				if owned, err = primifFindByMachineIDForUpdate(ctx, tx, host.id.String()); err != nil {
					return discDbErr(err)
				}
			}
			if isCurrent {
				if err := fdelForceCleanup(ctx, tx, host.id); err != nil {
					return err
				}
			}
			if req.GetDeleteInterfaces() {
				if err := fdelDeleteOwnedInterfaces(ctx, tx, *host, owned, req.GetReleasePreservedAddresses()); err != nil {
					return err
				}
				response.HostInterfacesDeleted = true
			}
			if isCurrent {
				// ek_cert_verification_status::delete_ca_verification_status_by_machine_id
				rows, err := tx.QueryContext(ctx, "DELETE FROM ek_cert_verification_status WHERE machine_id=$1 RETURNING "+discEkStatusColumns, host.id.String())
				if err == nil {
					err = errors.Join(rows.Err(), rows.Close())
				}
				if err != nil {
					slog.Error("Could not remove EK certificate status", "machine_id", host.id.String(), "error", err)
					return discDbErr(err)
				}
			}
		}

		for _, dpu := range dpus {
			if !current[dpu.id] {
				// The captured machine row is gone or was replaced: skip its
				// machine-scoped cleanup.
				response.DpuInterfacesDeleted = response.DpuInterfacesDeleted || req.GetDeleteInterfaces()
				continue
			}
			// Force deletion includes Admin loopbacks.
			if err := s.fdelReleaseVpcDpuLoopbacks(ctx, tx, dpu.id); err != nil {
				return err
			}
			if err := s.fdelReleaseOwned(ctx, tx, discPoolLoopbackIP, discSlotLoopbackIPv4, "loopback IP", dpu.id); err != nil {
				return err
			}
			if err := s.fdelReleaseOwned(ctx, tx, discPoolLoopbackIPv6, discSlotLoopbackIPv6, "loopback IP", dpu.id); err != nil {
				return err
			}
			// network_devices::dpu_to_network_device_map::delete (network_devices.rs:230)
			if _, err := scanStrings(tx.QueryContext(ctx, `DELETE from port_to_network_device_map WHERE dpu_id=$1 RETURNING dpu_id`, dpu.id.String())); err != nil {
				return discDbErr(err)
			}
			if err := s.fdelReleaseOwned(ctx, tx, discPoolFnnAsn, discSlotAsn, "ASN", dpu.id); err != nil {
				return err
			}
			var owned []primifInterface
			if req.GetDeleteInterfaces() {
				if owned, err = primifFindByMachineIDForUpdate(ctx, tx, dpu.id.String()); err != nil {
					return discDbErr(err)
				}
			}
			if err := fdelForceCleanup(ctx, tx, dpu.id); err != nil {
				return err
			}
			if req.GetDeleteInterfaces() {
				if err := fdelDeleteOwnedInterfaces(ctx, tx, dpu, owned, req.GetReleasePreservedAddresses()); err != nil {
					return err
				}
				response.DpuInterfacesDeleted = true
			}
		}

		// Optional permanent wipe of the retained boot pairs.
		if req.GetDeleteRetainedBootInterfaces() {
			for _, m := range machines {
				if m.bmc.Mac != nil {
					if err := fdelTakeRetainedBootInterface(ctx, tx, mac(*m.bmc.Mac)); err != nil {
						return err
					}
				}
				for _, i := range m.interfaces {
					if err := fdelTakeRetainedBootInterface(ctx, tx, mac(i.MacAddress)); err != nil {
						return err
					}
				}
			}
		}

		if req.GetDeleteBmcSuppressions() {
			if _, err := exploredb.SuppressionDeleteMany(ctx, tx, bmcMacs, exploredb.SubsystemSiteExplorer); err != nil {
				return discDbErr(err)
			}
			if _, err := exploredb.SuppressionDeleteMany(ctx, tx, dhcpSuppressionMacs, exploredb.SubsystemDhcp); err != nil {
				return discDbErr(err)
			}
		}
		// The dpf_bmc_rotation detach of a DPF-ingested host is not reached:
		// AdminForceDeleteMachine answers such a host before it gets here.
		return nil
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

// fdelForceCleanup is machine::force_cleanup (api-db machine.rs:2230).
func fdelForceCleanup(ctx context.Context, tx *sql.Tx, machineID machinemodel.MachineID) error {
	if _, err := tx.ExecContext(ctx, `call cleanup_machine_by_id($1)`, machineID.String()); err != nil {
		return discDbErr(err)
	}
	return nil
}

// fdelTakeRetainedBootInterface is retained_boot_interface::take_by_mac
// (retained_boot_interface.rs:130) with no window.
func fdelTakeRetainedBootInterface(ctx context.Context, tx *sql.Tx, m mac) error {
	rows, err := tx.QueryContext(ctx, "DELETE FROM retained_boot_interfaces WHERE mac_address = $1 "+
		"RETURNING boot_interface_id, "+
		"($2::bigint IS NULL OR recorded_at > NOW() - ($2::bigint * INTERVAL '1 second')) AS applicable", m.hw(), nil)
	if err == nil {
		err = errors.Join(rows.Err(), rows.Close())
	}
	return discDbErr(err)
}
