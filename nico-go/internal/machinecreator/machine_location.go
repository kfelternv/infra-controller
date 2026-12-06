package machinecreator

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/site-explorer/src/machine_location_reconciler.rs with
// `db::machine::find_rms_identities_by_bmc_ips` and
// `db::machine::update_slot_and_tray` (crates/api-db/src/machine.rs).

// rmsMachineLocationTimeout is `RMS_MACHINE_LOCATION_TIMEOUT`.
const rmsMachineLocationTimeout = 10 * time.Second

// BmcCredentials is the username and password of `Credentials::UsernamePassword`.
type BmcCredentials struct {
	Username string
	Password string
}

// BmcRootCredentialSource is the one `CredentialManager` lookup the location
// reconciler makes: `CredentialKey::BmcCredentials { BmcRoot { bmc_mac_address } }`.
// A nil result is Rust's `Ok(None)`.
type BmcRootCredentialSource interface {
	BmcRootCredentials(ctx context.Context, bmcMac nettype.MAC) (*BmcCredentials, error)
}

// MachineLocationTarget is `component_manager::MachineLocationTarget`. The
// rack profile is carried by its id (`RackProfileID`); Rust carries the
// `RackProfile` the id resolves to.
type MachineLocationTarget struct {
	NodeID        string
	RackID        string
	RackProfileID string
	BmcIP         netip.Addr
	BmcMac        nettype.MAC
	Credentials   *BmcCredentials
}

// MachineLocationObservation is `component_manager::MachineLocationObservation`.
type MachineLocationObservation struct {
	NodeID     string
	SlotNumber *uint32
	TrayIndex  *uint32
}

// MachineLocationProvider is Rust's `MachineInfoProvider`: `validate_profile`
// and `get_machine_locations`.
type MachineLocationProvider interface {
	MachineInfoProvider
	GetMachineLocations(ctx context.Context, targets []MachineLocationTarget) ([]MachineLocationObservation, error)
}

// MachineLocationEvents receives the reconciler's Events.
type MachineLocationEvents struct {
	// FetchFailed is `SiteExplorerMachineSlotTrayFetchFailed`.
	FetchFailed func(err string)
	// ResponseMissing is `SiteExplorerMachineSlotTrayResponseMissing`.
	ResponseMissing func()
	// ValueInvalid is `SiteExplorerMachineSlotTrayValueInvalid`; field is
	// "slot_number" or "tray_index".
	ValueInvalid func(field string, value uint32)
	// PersistenceFailed is `SiteExplorerMachineSlotTrayPersistenceFailed`.
	PersistenceFailed func(err, hostMachineID string)
}

// MachineLocationReconciler is `MachineLocationReconciler`: it fills missing
// machine slot and tray data from RMS.
type MachineLocationReconciler struct {
	Pool *sql.DB
	// RackProfiles holds the configured rack profile ids (`rack_profiles`).
	RackProfiles map[string]struct{}
	// MachineInfo is `machine_info_provider`; nil is `None`.
	MachineInfo MachineLocationProvider
	// Credentials is `credential_manager`.
	Credentials BmcRootCredentialSource
	Events      MachineLocationEvents

	// timeout replaces rmsMachineLocationTimeout in tests when non-zero.
	timeout time.Duration
}

// machineRmsIdentity is `MachineRmsIdentity`.
type machineRmsIdentity struct {
	ID            string
	BmcIP         netip.Addr
	BmcMacAddress nettype.MAC
	RackID        *string
	RackProfileID *string
	SlotNumber    *int32
	TrayIndex     *int32
}

// findRmsIdentitiesByBmcIPs is `db::machine::find_rms_identities_by_bmc_ips`.
func findRmsIdentitiesByBmcIPs(ctx context.Context, q Querier, bmcIPs []netip.Addr) ([]machineRmsIdentity, error) {
	const op = "machine::find_rms_identities_by_bmc_ips"
	ipStrings := make([]string, len(bmcIPs))
	for i, ip := range bmcIPs {
		ipStrings[i] = ip.String()
	}
	const query = `
        SELECT
            m.id::text,
            mia.address AS bmc_ip,
            mi.mac_address AS bmc_mac_address,
            m.rack_id,
            r.rack_profile_id,
            m.slot_number,
            m.tray_index
        FROM machines m
        LEFT JOIN racks r ON r.id = m.rack_id
        JOIN machine_interfaces mi
            ON mi.machine_id = m.id
            AND mi.interface_type = 'Bmc'
        JOIN machine_interface_addresses mia
            ON mia.interface_id = mi.id
        WHERE host(mia.address) = ANY($1)
    `
	rows, err := q.QueryContext(ctx, query, ipStrings)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []machineRmsIdentity
	for rows.Next() {
		var (
			identity   machineRmsIdentity
			ip, mac    string
			slot, tray sql.NullInt32
		)
		if err := rows.Scan(&identity.ID, &ip, &mac, &identity.RackID, &identity.RackProfileID, &slot, &tray); err != nil {
			return nil, queryErr(op, err)
		}
		if identity.BmcIP, err = netip.ParseAddr(strings.TrimSuffix(strings.TrimSuffix(ip, "/32"), "/128")); err != nil {
			return nil, queryErr(op, err)
		}
		if identity.BmcMacAddress, err = nettype.ParseMAC(mac); err != nil {
			return nil, queryErr(op, err)
		}
		if slot.Valid {
			identity.SlotNumber = &slot.Int32
		}
		if tray.Valid {
			identity.TrayIndex = &tray.Int32
		}
		out = append(out, identity)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	seen := make(map[netip.Addr]struct{}, len(out))
	for _, row := range out {
		if _, dup := seen[row.BmcIP]; dup {
			return nil, internalf("duplicate machine RMS identity mapping for bmc_ip=%s", row.BmcIP)
		}
		seen[row.BmcIP] = struct{}{}
	}
	return out, nil
}

// updateSlotAndTray is `db::machine::update_slot_and_tray`.
func updateSlotAndTray(ctx context.Context, q Querier, machineID machinemodel.MachineID, slotNumber, trayIndex *int32) error {
	if _, err := q.ExecContext(ctx,
		"UPDATE machines SET slot_number = COALESCE($1, slot_number), "+
			"tray_index = COALESCE($2, tray_index) WHERE id = $3",
		slotNumber, trayIndex, machineID.String()); err != nil {
		return queryErr("update_slot_and_tray", err)
	}
	return nil
}

// ReconcileMachineLocations is `reconcile_machine_locations`: best-effort
// fills missing machine location data in one RMS batch. bmcIPs are the
// identified hosts' `host_bmc_ip`.
func (r *MachineLocationReconciler) ReconcileMachineLocations(ctx context.Context, bmcIPs []netip.Addr) error {
	if r.MachineInfo == nil {
		return nil
	}
	if len(bmcIPs) == 0 {
		return nil
	}

	identities, err := findRmsIdentitiesByBmcIPs(ctx, r.Pool, bmcIPs)
	if err != nil {
		return err
	}

	machineIDsByNodeID := map[string]machinemodel.MachineID{}
	var targets []MachineLocationTarget

	for _, identity := range identities {
		if identity.SlotNumber != nil && identity.TrayIndex != nil {
			continue
		}
		if identity.RackID == nil {
			continue
		}
		rackID := *identity.RackID
		if identity.RackProfileID == nil {
			slog.Warn("Rack has no rack_profile_id for RMS slot and tray reconciliation",
				"rack_id", rackID, "host_machine_id", identity.ID)
			continue
		}
		rackProfileID := *identity.RackProfileID
		if _, ok := r.RackProfiles[rackProfileID]; !ok {
			slog.Warn("Rack profile is not configured for RMS slot and tray reconciliation",
				"rack_id", rackID, "rack_profile_id", rackProfileID, "host_machine_id", identity.ID)
			continue
		}
		if err := r.MachineInfo.ValidateProfile(rackProfileID); err != nil {
			slog.Warn("Rack profile cannot identify a compute node for RMS slot and tray reconciliation",
				"error", err, "rack_id", rackID, "rack_profile_id", rackProfileID, "host_machine_id", identity.ID)
			continue
		}
		hostMachineID, err := machinemodel.ParseMachineID(identity.ID)
		if err != nil {
			slog.Warn("Invalid machine ID during RMS slot and tray reconciliation",
				"error", err, "host_machine_id", identity.ID)
			continue
		}
		// `.await.ok().flatten()`: a failed lookup is no credentials.
		var credentials *BmcCredentials
		if r.Credentials != nil {
			if found, err := r.Credentials.BmcRootCredentials(ctx, identity.BmcMacAddress); err == nil {
				credentials = found
			}
		}

		machineIDsByNodeID[identity.ID] = hostMachineID
		targets = append(targets, MachineLocationTarget{
			NodeID:        identity.ID,
			RackID:        rackID,
			RackProfileID: rackProfileID,
			BmcIP:         identity.BmcIP,
			BmcMac:        identity.BmcMacAddress,
			Credentials:   credentials,
		})
	}

	if len(targets) == 0 {
		return nil
	}

	timeout := rmsMachineLocationTimeout
	if r.timeout != 0 {
		timeout = r.timeout
	}
	type result struct {
		response []MachineLocationObservation
		err      error
	}
	// tokio::time::timeout drops the provider future at the deadline; here
	// the provider's context is cancelled and its late result is discarded.
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan result, 1)
	go func() {
		response, err := r.MachineInfo.GetMachineLocations(callCtx, targets)
		done <- result{response, err}
	}()
	var response []MachineLocationObservation
	select {
	case got := <-done:
		if got.err != nil {
			r.fetchFailed(got.err.Error())
			return nil
		}
		response = got.response
	case <-callCtx.Done():
		if ctx.Err() != nil {
			// The caller's own cancellation, not the RMS deadline.
			return ctx.Err()
		}
		r.fetchFailed(fmt.Sprintf("RMS slot and tray lookup timed out after %s", rustDuration(timeout)))
		return nil
	}

	for _, details := range response {
		hostMachineID, ok := machineIDsByNodeID[details.NodeID]
		if !ok {
			slog.Warn("RMS returned unrequested machine slot and tray data", "rms_node_id", details.NodeID)
			continue
		}
		delete(machineIDsByNodeID, details.NodeID)

		slotNumber, trayIndex := r.machineLocationValues(details.SlotNumber, details.TrayIndex)
		r.persistMachineSlotAndTray(ctx, hostMachineID, slotNumber, trayIndex)
	}

	for range machineIDsByNodeID {
		if r.Events.ResponseMissing != nil {
			r.Events.ResponseMissing()
		}
	}
	return nil
}

func (r *MachineLocationReconciler) fetchFailed(err string) {
	if r.Events.FetchFailed != nil {
		r.Events.FetchFailed(err)
	}
}

// rustDuration renders d as Rust's `{:?}` does for the whole or fractional
// seconds used here ("10s", "50ms").
func rustDuration(d time.Duration) string { return d.String() }

// rmsLocationValue is `rms_location_value`: a value above i32::MAX is
// returned as invalid.
func rmsLocationValue(value *uint32) (*int32, bool) {
	if value == nil {
		return nil, true
	}
	if *value > math.MaxInt32 {
		return nil, false
	}
	v := int32(*value)
	return &v, true
}

// machineLocationValues is `machine_location_values`.
func (r *MachineLocationReconciler) machineLocationValues(slotNumber, trayIndex *uint32) (*int32, *int32) {
	slot, ok := rmsLocationValue(slotNumber)
	if !ok && r.Events.ValueInvalid != nil {
		r.Events.ValueInvalid("slot_number", *slotNumber)
	}
	tray, ok := rmsLocationValue(trayIndex)
	if !ok && r.Events.ValueInvalid != nil {
		r.Events.ValueInvalid("tray_index", *trayIndex)
	}
	return slot, tray
}

// persistMachineSlotAndTray is `persist_machine_slot_and_tray`: one
// transaction per machine, failures reported as Events only.
func (r *MachineLocationReconciler) persistMachineSlotAndTray(ctx context.Context, hostMachineID machinemodel.MachineID, slotNumber, trayIndex *int32) {
	failed := func(err error) {
		if r.Events.PersistenceFailed != nil {
			r.Events.PersistenceFailed(err.Error(), hostMachineID.String())
		}
	}
	tx, err := r.Pool.BeginTx(ctx, nil)
	if err != nil {
		failed(err)
		return
	}
	if err := updateSlotAndTray(ctx, tx, hostMachineID, slotNumber, trayIndex); err != nil {
		failed(err)
		if rerr := tx.Rollback(); rerr != nil {
			slog.Warn("rollback failed", "context", "site-explorer slot and tray update after operation failure", "error", rerr)
		}
	} else if err := tx.Commit(); err != nil {
		failed(err)
	}
}
