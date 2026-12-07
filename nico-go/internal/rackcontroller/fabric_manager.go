package rackcontroller

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// This file ports crates/rack-controller/src/fabric_manager.rs, the switch
// part of crates/rack/src/firmware_update.rs that ConfigureNmxCluster reads
// its inventory with, and the switch queries of crates/api-db/src/switch.rs
// those call.

// firmwareUpgradeDeviceInfo is model::rack::FirmwareUpgradeDeviceInfo.
type firmwareUpgradeDeviceInfo struct {
	NodeID      string
	Mac         string
	BmcIP       string
	BmcUsername string
	BmcPassword string
	OsMac       *string
	OsIP        *string
	OsUsername  *string
	OsPassword  *string
	OsHostname  *string
}

// rackSwitchFirmwareInventory is rack::firmware_update::RackSwitchFirmwareInventory
// (firmware_update.rs:43).
type rackSwitchFirmwareInventory struct {
	SwitchIDs []string
	Switches  []firmwareUpgradeDeviceInfo
}

func derefOr(s *string, fallback string) string {
	if s == nil {
		return fallback
	}
	return *s
}

// fetchBmcCredentials is fetch_bmc_credentials (firmware_update.rs:204): the
// per-device BMC root credentials of the MAC. There is no site-wide fallback.
func fetchBmcCredentials(ctx context.Context, credentials secrets.CredentialManager, bmcMac nettype.MAC) (string, string, error) {
	key := secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac}}
	creds, err := credentials.GetCredentials(ctx, key)
	if err != nil {
		return "", "", err
	}
	if creds == nil {
		return "", "", fmt.Errorf("no per-device BMC credentials found for %s; the device must be (re)ingested", bmcMac)
	}
	return creds.Username, creds.Password, nil
}

// fetchNvosCredentials is fetch_nvos_credentials (firmware_update.rs:229):
// nil when the credentials are missing or cannot be read.
func fetchNvosCredentials(ctx context.Context, credentials secrets.CredentialManager, bmcMac nettype.MAC) *secrets.Credentials {
	creds, err := credentials.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
	if err != nil {
		return nil
	}
	return creds
}

// switchEndpointToFirmwareDeviceInfo is switch_endpoint_to_firmware_device_info
// (firmware_update.rs:174).
func switchEndpointToFirmwareDeviceInfo(ctx context.Context, credentials secrets.CredentialManager, row componentmanager.SwitchEndpointRow) (firmwareUpgradeDeviceInfo, error) {
	bmcUsername, bmcPassword, err := fetchBmcCredentials(ctx, credentials, row.BmcMac)
	if err != nil {
		return firmwareUpgradeDeviceInfo{}, err
	}
	nvosCreds := fetchNvosCredentials(ctx, credentials, row.BmcMac)

	info := firmwareUpgradeDeviceInfo{
		NodeID:      row.SwitchID,
		Mac:         row.BmcMac.String(),
		BmcIP:       row.BmcIP.String(),
		BmcUsername: bmcUsername,
		BmcPassword: bmcPassword,
	}
	if row.NvosMac != nil {
		mac := row.NvosMac.String()
		info.OsMac = &mac
	}
	if row.NvosIP != nil {
		ip := row.NvosIP.String()
		info.OsIP = &ip
	}
	if nvosCreds != nil {
		username, password := nvosCreds.Username, nvosCreds.Password
		info.OsUsername = &username
		info.OsPassword = &password
	}
	if row.NvosHostname != nil && *row.NvosHostname != "" {
		hostname := *row.NvosHostname
		info.OsHostname = &hostname
	}
	return info, nil
}

// loadRackSwitchFirmwareInventory is load_rack_switch_firmware_inventory
// (firmware_update.rs:136): the rack's switches that are not deleted, each
// resolved to its endpoints and credentials.
func loadRackSwitchFirmwareInventory(ctx context.Context, db *sql.DB, credentials secrets.CredentialManager, rackID ID) (rackSwitchFirmwareInventory, error) {
	switchIDs, err := findSwitchIDs(ctx, db, componentSearchFilter{rackID: &rackID})
	if err != nil {
		return rackSwitchFirmwareInventory{}, err
	}
	endpoints, err := componentmanager.FindSwitchEndpointsByIDs(ctx, db, switchIDs)
	if err != nil {
		return rackSwitchFirmwareInventory{}, err
	}
	switches := make([]firmwareUpgradeDeviceInfo, 0, len(endpoints))
	for _, endpoint := range endpoints {
		info, err := switchEndpointToFirmwareDeviceInfo(ctx, credentials, endpoint)
		if err != nil {
			return rackSwitchFirmwareInventory{}, err
		}
		switches = append(switches, info)
	}
	return rackSwitchFirmwareInventory{SwitchIDs: switchIDs, Switches: switches}, nil
}

// validateSwitchInventoryForNmxCluster is
// validate_switch_inventory_for_nmx_cluster (fabric_manager.rs:33).
func validateSwitchInventoryForNmxCluster(switches []firmwareUpgradeDeviceInfo) (cause string, ok bool) {
	for _, s := range switches {
		if derefOr(s.OsIP, "") == "" {
			return fmt.Sprintf("switch %s is missing an NVOS IP address for ConfigureNmxCluster", s.NodeID), false
		}
		if derefOr(s.OsUsername, "") == "" || derefOr(s.OsPassword, "") == "" {
			return fmt.Sprintf("switch %s is missing NVOS credentials for ConfigureNmxCluster", s.NodeID), false
		}
	}
	return "", true
}

// fabricManagerDisplayStatus is FabricManagerStatus::display_status
// (switch/mod.rs:167).
func fabricManagerDisplayStatus(status componentmanager.FabricManagerStatus) string {
	if status.IsControlPlaneConfigured() {
		return "running"
	}
	return "not_running"
}

// fabricManagerStatusJSON is serde's encoding of model::switch::FabricManagerStatus
// (switch/mod.rs:153).
func fabricManagerStatusJSON(status componentmanager.FabricManagerStatus) string {
	opt := func(s *string) string {
		if s == nil {
			return "null"
		}
		return string(jsonString(*s))
	}
	return `{"fabric_manager_state":` + string(jsonString(string(status.FabricManagerState))) +
		`,"addition_info":` + opt(status.AdditionInfo) +
		`,"reason":` + opt(status.Reason) +
		`,"error_message":` + opt(status.ErrorMessage) + `}`
}

// updateFabricManagerStatus is db::switch::update_fabric_manager_status
// (switch.rs:610) with a status.
func updateFabricManagerStatus(ctx context.Context, q Querier, switchID string, status componentmanager.FabricManagerStatus) error {
	const query = "UPDATE switches SET fabric_manager_status = $1 WHERE id = $2 RETURNING id"
	var id string
	switch err := q.QueryRowContext(ctx, query, fabricManagerStatusJSON(status), switchID).Scan(&id); {
	case err == sql.ErrNoRows:
		return nil
	case err != nil:
		return queryErr("update_fabric_manager_status", err)
	}
	return nil
}

// setPrimarySwitchForRack is db::switch::set_primary_switch_for_rack
// (switch.rs:694).
func setPrimarySwitchForRack(ctx context.Context, q Querier, rackID ID, primarySwitchID string) error {
	const query = "UPDATE switches SET is_primary = (id = $1) WHERE rack_id = $2"
	if _, err := q.ExecContext(ctx, query, primarySwitchID, rackID.String()); err != nil {
		return queryErr("set_primary_switch_for_rack", err)
	}
	return nil
}

// persistFabricManagerStatuses is persist_fabric_manager_statuses
// (fabric_manager.rs:56). ok false carries the cause.
func persistFabricManagerStatuses(ctx context.Context, tx *sql.Tx, rackID ID, switches []firmwareUpgradeDeviceInfo, response componentmanager.ScaleUpFabricServiceStatuses) (cause string, ok bool) {
	switch response.Status.Kind {
	case componentmanager.FabricResponseSuccess:
	case componentmanager.FabricResponseFailure:
		return "RMS BatchGetScaleUpFabricServiceStatus returned failure for ConfigureNmxCluster", false
	default:
		return fmt.Sprintf("RMS BatchGetScaleUpFabricServiceStatus returned unknown status code %d for ConfigureNmxCluster", response.Status.Raw), false
	}

	for _, s := range switches {
		entry, found := response.ServiceStatuses[s.NodeID]
		if !found {
			return fmt.Sprintf("RMS did not return fabric-manager status for switch %s", s.NodeID), false
		}
		if _, err := explorermodel.ParseSwitchID(s.NodeID); err != nil {
			return fmt.Sprintf("invalid switch id %s while persisting fabric-manager status: %s", s.NodeID, err), false
		}
		if err := updateFabricManagerStatus(ctx, tx, s.NodeID, entry); err != nil {
			return fmt.Sprintf("failed to persist fabric-manager status for switch %s: %s", s.NodeID, err), false
		}
		slog.Info("Persisted FabricManager status for switch",
			"rack_id", rackID,
			"switch_id", s.NodeID,
			"fabric_manager_status", fabricManagerDisplayStatus(entry),
			"raw_fabric_manager_state", entry.FabricManagerState,
			"error_message", derefOr(entry.ErrorMessage, ""))
	}
	return "", true
}

// observedPrimarySwitch is observed_primary_switch (fabric_manager.rs:121):
// the one enabled switch RMS reports. ok false carries the cause.
func observedPrimarySwitch(switches []firmwareUpgradeDeviceInfo, response componentmanager.ScaleUpFabricStatus) (primary string, cause string, ok bool) {
	switch response.Status.Kind {
	case componentmanager.FabricResponseSuccess:
	case componentmanager.FabricResponseFailure:
		details := response.ErrorMessage
		if strings.TrimSpace(details) == "" {
			details = "no error details provided"
		}
		return "", fmt.Sprintf("RMS GetScaleUpFabricStatus failed: %s", details), false
	default:
		return "", fmt.Sprintf("RMS GetScaleUpFabricStatus returned invalid status %d", response.Status.Raw), false
	}

	if response.Switches == nil {
		return "", "RMS GetScaleUpFabricStatus returned no fabric status", false
	}

	var enabled []componentmanager.ScaleUpFabricSwitchStatus
	for _, s := range *response.Switches {
		if s.Enabled {
			enabled = append(enabled, s)
		}
	}
	if len(enabled) == 0 {
		return "", "RMS GetScaleUpFabricStatus reported no primary switch", false
	}
	if len(enabled) > 1 {
		return "", "RMS GetScaleUpFabricStatus reported multiple primary switches", false
	}
	enabledSwitch := enabled[0]

	if _, err := explorermodel.ParseSwitchID(enabledSwitch.NodeID); err != nil {
		return "", fmt.Sprintf("RMS returned invalid primary switch ID '%s': %s", enabledSwitch.NodeID, err), false
	}

	inRack := false
	for _, s := range switches {
		if s.NodeID == enabledSwitch.NodeID {
			inRack = true
			break
		}
	}
	if !inRack {
		return "", fmt.Sprintf("RMS returned primary switch %s outside the submitted rack", enabledSwitch.NodeID), false
	}

	if strings.TrimSpace(enabledSwitch.ErrorMessage) != "" {
		return "", fmt.Sprintf("RMS failed to inspect primary switch %s: %s", enabledSwitch.NodeID, enabledSwitch.ErrorMessage), false
	}

	return enabledSwitch.NodeID, "", true
}

// persistPrimarySwitch is persist_primary_switch (fabric_manager.rs:188).
// ok false carries the cause.
func persistPrimarySwitch(ctx context.Context, tx *sql.Tx, rackID ID, primarySwitchNodeID string) (cause string, ok bool) {
	if _, err := explorermodel.ParseSwitchID(primarySwitchNodeID); err != nil {
		return fmt.Sprintf("selected primary switch '%s' is not a valid SwitchId: %s", primarySwitchNodeID, err), false
	}
	if err := setPrimarySwitchForRack(ctx, tx, rackID, primarySwitchNodeID); err != nil {
		return fmt.Sprintf("failed to persist primary switch '%s' for rack %s: %s", primarySwitchNodeID, rackID, err), false
	}
	return "", true
}

// switchEndpointFromFirmwareDevice is switch_endpoint_from_firmware_device
// (fabric_manager.rs:222). ok false carries the cause.
func switchEndpointFromFirmwareDevice(device firmwareUpgradeDeviceInfo) (endpoint componentmanager.SwitchEndpoint, cause string, ok bool) {
	bmcMac, err := nettype.ParseMAC(device.Mac)
	if err != nil {
		return endpoint, fmt.Sprintf("switch %s has invalid BMC MAC: %s", device.NodeID, err), false
	}
	bmcIP, err := netip.ParseAddr(device.BmcIP)
	if err != nil {
		return endpoint, fmt.Sprintf("switch %s has invalid BMC IP: %s", device.NodeID, err), false
	}
	nvosMac, err := nettype.ParseMAC(derefOr(device.OsMac, ""))
	if err != nil {
		return endpoint, fmt.Sprintf("switch %s has invalid NVOS MAC: %s", device.NodeID, err), false
	}
	nvosIP, err := netip.ParseAddr(derefOr(device.OsIP, ""))
	if err != nil {
		return endpoint, fmt.Sprintf("switch %s has invalid NVOS IP: %s", device.NodeID, err), false
	}

	endpoint = componentmanager.SwitchEndpoint{
		BmcIP:          bmcIP,
		BmcMac:         bmcMac,
		NvosIP:         nvosIP,
		NvosMac:        nvosMac,
		BmcCredentials: secrets.NewCredentials(device.BmcUsername, device.BmcPassword),
		NvosCredentials: secrets.NewCredentials(
			derefOr(device.OsUsername, device.BmcUsername),
			derefOr(device.OsPassword, device.BmcPassword)),
	}
	// none_if_empty
	if device.OsHostname != nil && *device.OsHostname != "" {
		hostname := *device.OsHostname
		endpoint.NvosHostName = &hostname
	}
	return endpoint, "", true
}

// nvosEndpointOrder is switch::NVOS_ENDPOINT_ORDER (switch.rs:52).
const nvosEndpointOrder = `
    (NOT nvos_esi.is_primary),
    (nvos_mia.address IS NULL),
    family(nvos_mia.address) NULLS LAST,
    nvos_mi.segment_id,
    nvos_mia.address NULLS LAST,
    nvos_mi.mac_address NULLS LAST
`

// sqlFindSwitchCertificateEndpointCandidates is the query of
// db::switch::find_switch_certificate_endpoint_candidates_by_rack_id
// (switch.rs:1035).
const sqlFindSwitchCertificateEndpointCandidates = `
        SELECT DISTINCT ON (s.id)
            s.id                 AS switch_id,
            s.bmc_mac_address    AS bmc_mac,
            nvos_mi.mac_address  AS nvos_mac,
            nvos_mia.address     AS nvos_ip,
            CASE
                WHEN nvos_d.name IS NOT NULL AND nvos_d.name <> '' THEN
                    nvos_mi.hostname || '.' || nvos_d.name
                ELSE nvos_mi.hostname
            END                  AS nvos_hostname
        FROM switches s
        LEFT JOIN expected_switches es
            ON es.bmc_mac_address = s.bmc_mac_address
        LEFT JOIN expected_switch_nvos_interfaces nvos_esi
            ON nvos_esi.bmc_mac_address = es.bmc_mac_address
        LEFT JOIN machine_interfaces nvos_mi
            ON nvos_mi.mac_address = nvos_esi.mac_address
        LEFT JOIN machine_interface_addresses nvos_mia
            ON nvos_mia.interface_id = nvos_mi.id
        LEFT JOIN domains nvos_d
            ON nvos_d.id = nvos_mi.domain_id
        WHERE s.rack_id = $1
          AND s.deleted IS NULL
        ORDER BY s.id, ` + nvosEndpointOrder + `
    `

// switchCertificateEndpointCandidateRow is
// db::switch::SwitchCertificateEndpointCandidateRow (switch.rs:892).
type switchCertificateEndpointCandidateRow struct {
	SwitchID     string
	BmcMac       *nettype.MAC
	NvosMac      *nettype.MAC
	NvosIP       *netip.Addr
	NvosHostname *string
}

// columnText is a text, macaddr or inet column as text; ok false is NULL.
func columnText(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, true
	case []byte:
		return string(t), true
	}
	return fmt.Sprint(v), true
}

// findSwitchCertificateEndpointCandidatesByRackID is
// db::switch::find_switch_certificate_endpoint_candidates_by_rack_id
// (switch.rs:1035): one row per switch of the rack that is not deleted,
// ordered by switch id.
func findSwitchCertificateEndpointCandidatesByRackID(ctx context.Context, q Querier, rackID ID) ([]switchCertificateEndpointCandidateRow, error) {
	const op = "switch::find_switch_certificate_endpoint_candidates_by_rack_id"
	rows, err := q.QueryContext(ctx, sqlFindSwitchCertificateEndpointCandidates, rackID.String())
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	var out []switchCertificateEndpointCandidateRow
	for rows.Next() {
		var (
			row                                   switchCertificateEndpointCandidateRow
			bmcMac, nvosMac, nvosIP, nvosHostname any
		)
		if err := rows.Scan(&row.SwitchID, &bmcMac, &nvosMac, &nvosIP, &nvosHostname); err != nil {
			return nil, queryErr(op, err)
		}
		if text, ok := columnText(bmcMac); ok {
			mac, err := nettype.ParseMAC(text)
			if err != nil {
				return nil, queryErr(op, columnDecode("bmc_mac", err))
			}
			row.BmcMac = &mac
		}
		if text, ok := columnText(nvosMac); ok {
			mac, err := nettype.ParseMAC(text)
			if err != nil {
				return nil, queryErr(op, columnDecode("nvos_mac", err))
			}
			row.NvosMac = &mac
		}
		if text, ok := columnText(nvosIP); ok {
			// An inet value that is not a host address carries its prefix
			// length.
			if i := strings.IndexByte(text, '/'); i >= 0 {
				text = text[:i]
			}
			addr, err := netip.ParseAddr(text)
			if err != nil {
				return nil, queryErr(op, columnDecode("nvos_ip", err))
			}
			row.NvosIP = &addr
		}
		if text, ok := columnText(nvosHostname); ok {
			row.NvosHostname = &text
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}
