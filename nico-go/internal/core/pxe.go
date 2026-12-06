package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetPxeInstructions: crates/api-core/src/handlers/pxe.rs:31,
// crates/api-core/src/ipxe.rs and handlers/client_resolution.rs.

// --- client resolution (handlers/client_resolution.rs) -----------------------

// pxeInstance is the part of InstanceSnapshotPgJson (api-model
// instance/snapshot.rs:199) and of the joined operating_systems row the PXE
// path reads. Core decodes and validates every column of both rows; columns
// not listed here are not checked.
type pxeInstance struct {
	ID                   string  `json:"id"`
	MachineID            string  `json:"machine_id"`
	UseCustomPxeOnBoot   *bool   `json:"use_custom_pxe_on_boot"`
	OsUserData           *string `json:"os_user_data"`
	OsIpxeScript         *string `json:"os_ipxe_script"`
	OsAlwaysBootWithIpxe *bool   `json:"os_always_boot_with_ipxe"`
	OsExternalBootID     *string `json:"os_external_boot_id"`
	OsImageID            *string `json:"os_image_id"`
	OperatingSystemID    *string `json:"operating_system_id"`
}

type pxeOsRow struct {
	ID            string  `json:"id"`
	Type          *string `json:"type"`
	AllowOverride *bool   `json:"allow_override"`
	IpxeScript    *string `json:"ipxe_script"`
	UserData      *string `json:"user_data"`
}

// OperatingSystemVariant (api-model os.rs).
const (
	osVariantIpxe = iota
	osVariantOperatingSystemID
	osVariantOsImage
	osVariantExternal
)

// pxeInstanceSnapshot is the part of InstanceSnapshot the PXE path reads.
type pxeInstanceSnapshot struct {
	ID                 string
	MachineID          string
	UseCustomPxeOnBoot bool
	// config.os
	Variant    int
	IpxeScript string // Ipxe
	VariantID  string // OperatingSystemId, OsImage
	UserData   *string
	EveryBoot  bool // run_provisioning_instructions_on_every_boot
}

const (
	osTypeIpxe          = "iPXE"               // OS_TYPE_IPXE
	osTypeTemplatedIpxe = "ipxe_os_definition" // OS_TYPE_TEMPLATED_IPXE
)

const instanceFindByIDSQL = `SELECT row_to_json(i.*) AS instance, row_to_json(o.*) AS operating_system
        FROM instances i
        LEFT JOIN operating_systems o ON i.operating_system_id = o.id AND o.deleted IS NULL
        WHERE i.id = $1`

// instanceFindByID is db::instance::find_by_id (api-db instance.rs:449) with
// `TryFrom<InstanceAndOsRow> for InstanceSnapshot` (:418) and
// build_operating_system_for_snapshot (:369). A missing row is (nil, nil).
func instanceFindByID(ctx context.Context, q querier, id string) (*pxeInstanceSnapshot, error) {
	var instanceJSON string
	var osJSON sql.NullString
	err := q.QueryRowContext(ctx, instanceFindByIDSQL, id).Scan(&instanceJSON, &osJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var row pxeInstance
	if err := json.Unmarshal([]byte(instanceJSON), &row); err != nil {
		return nil, err
	}
	if row.UseCustomPxeOnBoot == nil || row.OsIpxeScript == nil || row.OsAlwaysBootWithIpxe == nil {
		return nil, fmt.Errorf("instance %s: a required boot column is null", row.ID)
	}
	snap := &pxeInstanceSnapshot{
		ID: row.ID, MachineID: row.MachineID, UseCustomPxeOnBoot: *row.UseCustomPxeOnBoot,
		UserData: row.OsUserData, EveryBoot: *row.OsAlwaysBootWithIpxe,
	}

	if osJSON.Valid {
		var os pxeOsRow
		if err := json.Unmarshal([]byte(osJSON.String), &os); err != nil {
			return nil, err
		}
		if os.Type == nil || os.AllowOverride == nil {
			return nil, fmt.Errorf("operating_system %s: a required column is null", os.ID)
		}
		if snap.UserData == nil {
			snap.UserData = os.UserData
		}
		switch *os.Type {
		case osTypeIpxe:
			snap.Variant = osVariantIpxe
			if *os.AllowOverride && *row.OsIpxeScript != "" {
				snap.IpxeScript = *row.OsIpxeScript
			} else if os.IpxeScript != nil {
				snap.IpxeScript = *os.IpxeScript
			}
		case osTypeTemplatedIpxe:
			snap.Variant, snap.VariantID = osVariantOperatingSystemID, os.ID
		default:
			// "unexpected operating_system type, falling back to inline iPXE"
			snap.Variant = osVariantIpxe
			if os.IpxeScript != nil {
				snap.IpxeScript = *os.IpxeScript
			} else {
				snap.IpxeScript = *row.OsIpxeScript
			}
		}
		return snap, nil
	}

	// No OS row: `TryFrom<InstanceSnapshotPgJson>` (snapshot.rs:346).
	// Priority: External boot > operating_system_id > os_image_id > inline iPXE.
	switch {
	case row.OsExternalBootID != nil:
		snap.Variant, snap.VariantID = osVariantExternal, *row.OsExternalBootID
	case row.OperatingSystemID != nil:
		snap.Variant, snap.VariantID = osVariantOperatingSystemID, *row.OperatingSystemID
	case row.OsImageID != nil:
		snap.Variant, snap.VariantID = osVariantOsImage, *row.OsImageID
	case strings.TrimSpace(*row.OsIpxeScript) != "":
		snap.Variant, snap.IpxeScript = osVariantIpxe, *row.OsIpxeScript
	default:
		return nil, internalf("instance snapshot try_from: error occurred while decoding column os_ipxe_script: " +
			"instance has no operating_system_id, no os_image_id, and no iPXE script")
	}
	return snap, nil
}

// overlayOwner is OverlayAddressOwner: one instance and the segments on which
// it holds the address.
type overlayOwner struct {
	instance   *pxeInstanceSnapshot
	segmentIDs []string
}

var errOverlayAmbiguous = errors.New("ambiguous overlay owner")

// findOverlayAddressOwner is find_overlay_address_owner (:116). It returns
// (nil, nil) for NotFound and errOverlayAmbiguous for Ambiguous.
func findOverlayAddressOwner(ctx context.Context, q querier, clientIP netip.Addr) (*overlayOwner, error) {
	// db::instance_address::find_all_by_address (api-db instance_address.rs:82).
	rows, err := q.QueryContext(ctx, `SELECT instance_id, segment_id, vpc_id, address, prefix, hostname FROM instance_addresses
        WHERE address = $1::inet
        ORDER BY vpc_id, segment_id, instance_id`, clientIP)
	if err != nil {
		return nil, err
	}
	var instanceIDs, segmentIDs []string
	for rows.Next() {
		var instanceID, segmentID, vpcID, address, prefix string
		var hostname sql.NullString
		if err := rows.Scan(&instanceID, &segmentID, &vpcID, &address, &prefix, &hostname); err != nil {
			rows.Close()
			return nil, err
		}
		instanceIDs = append(instanceIDs, instanceID)
		segmentIDs = append(segmentIDs, segmentID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(instanceIDs) == 0 {
		return nil, nil
	}
	for _, id := range instanceIDs {
		if id != instanceIDs[0] {
			return nil, errOverlayAmbiguous
		}
	}
	instance, err := instanceFindByID(ctx, q, instanceIDs[0])
	if err != nil {
		return nil, err
	}
	if instance == nil {
		return nil, failedPrecondition("client IP %s ownership changed during resolution", clientIP)
	}
	return &overlayOwner{instance, segmentIDs}, nil
}

// isSameHostInbandInterface is is_same_host_inband_interface (:172).
func isSameHostInbandInterface(mi *ifaceSnap, owner *overlayOwner) bool {
	return mi.MachineID != nil && *mi.MachineID == owner.instance.MachineID &&
		mi.InterfaceType == "Data" && mi.SegType == "host_inband" &&
		contains(owner.segmentIDs, mi.SegmentID)
}

// resolveMachineInterface is resolve_machine_interface (:238) over
// resolve_client_ip (:188) with PreferredLookup::MachineInterface.
//
// Not ported: an address owned only by an instance (resolution through the
// instance's network attachments, :244-322) answers Unimplemented.
func resolveMachineInterface(ctx context.Context, q querier, clientIP netip.Addr) (*ifaceSnap, error) {
	mi, err := interfaceByIP(ctx, q, clientIP)
	if err != nil {
		return nil, err
	}
	owner, err := findOverlayAddressOwner(ctx, q, clientIP)
	switch {
	case errors.Is(err, errOverlayAmbiguous):
		return nil, failedPrecondition("client IP %s matches more than one overlay instance", clientIP)
	case err != nil:
		return nil, err
	case mi == nil && owner == nil:
		return nil, notFound("Client", clientIP.String())
	case owner == nil:
		return mi, nil
	case mi == nil:
		return nil, unimplemented("GetPxeInstructions for client IP %s owned only by instance %s "+
			"(resolution through instance network attachments) is not ported", clientIP, owner.instance.ID)
	case isSameHostInbandInterface(mi, owner):
		return mi, nil
	}
	return nil, failedPrecondition("client IP %s matches unrelated underlay and overlay owners", clientIP)
}

// --- scripts (ipxe.rs) -------------------------------------------------------

// Machine types of a machine id (carbide_uuid MachineType).
const (
	machineTypeDpu           = 'd'
	machineTypeHost          = 'h'
	machineTypePredictedHost = 'p'
)

// pxeInstructionForArch is get_pxe_instruction_for_arch (:195) with
// InstructionGenerator::serialize_pxe_instructions (:168).
func pxeInstructionForArch(arch pb.MachineArchitecture, interfaceID string, m mac, console string, machineType byte) string {
	isScout := arch == pb.MachineArchitecture_X86 ||
		machineType == machineTypeHost || machineType == machineTypePredictedHost

	scoutCommandLine := "mac=" + m.String() + " console=tty0 console=" + console +
		",115200 pci=realloc=off iommu=off cli_cmd=auto-detect machine_id=" + interfaceID +
		" server_uri=[api_url] pxe_uri=${nico-service-url} ds=nocloud;s=${scout-cloudinit-url}"

	var kernel, commandLine string
	var initrd *string
	switch {
	case arch == pb.MachineArchitecture_ARM && isScout:
		kernel, commandLine = "${base-url}/internal/aarch64/scout.efi", scoutCommandLine
	case arch == pb.MachineArchitecture_ARM:
		// For the DPUs, bfks => BlueField Kick Start script
		kernel = "${base-url}/internal/aarch64/carbide.efi"
		commandLine = "console=tty0 console=ttyS0,115200 console=ttyAMA0 console=hvc0 ip=dhcp cli_cmd=auto-detect " +
			"bfnet=oob_net0:dhcp bfks=${dpu-cloudinit-url}/user-data machine_id=" + interfaceID +
			" server_uri=[api_url] pxe_uri=[pxe_url]"
		initrd = ptrTo("${base-url}/internal/aarch64/carbide.root")
	default: // X86
		kernel, commandLine = "${base-url}/internal/x86_64/scout.efi", scoutCommandLine
	}

	var instructions string
	if initrd != nil {
		instructions = "\nkernel " + kernel + " initrd=initrd.img " + commandLine + " ||\n" +
			"imgfetch --name initrd.img " + *initrd + " ||\n" +
			"boot ||\n"
	} else {
		instructions = "\nkernel " + kernel + " " + commandLine + " ||\n" +
			"boot ||\n"
	}

	if isScout {
		// Older PXE wrappers substitute `[pxe_url]` but leave `nico-service-url` unset.
		return "set nico-service-url [pxe_url]\n" +
			"isset ${nico-discovered-pxe-url} && set nico-service-url ${nico-discovered-pxe-url} ||\n" +
			instructions
	}
	return instructions
}

func ptrTo[T any](v T) *T { return &v }

const pxeUnknownHostInstructions = "\n" +
	"echo this is an unknown host interface, not PXE booting ||\n" +
	"sleep 5 ||\n" +
	"ifclose ||\n" +
	"exit ||\n" +
	"        "

func pxeStateHeader(machineID, interfaceID, state string) string {
	return "\n" +
		"echo Machine ID: " + machineID + "\n" +
		"echo Interface ID: " + interfaceID + "\n" +
		"echo Current state: " + state + "\n"
}

const pxeExitNotice = "echo This state assumes an OS is provisioned and will exit into the OS in 5 seconds. " +
	"To re-run iPXE instructions and OS installation, trigger a reboot request with flag " +
	"rebootWithCustomIpxe/boot_with_custom_ipxe set. ||\n"

// pxeErrorInstructions is the error_instructions closure (:296).
func pxeErrorInstructions(machineID, interfaceID, state string) string {
	return pxeStateHeader(machineID, interfaceID, state) +
		"echo Could not continue boot due to invalid state ||\n" +
		"sleep 5 ||\n" +
		"ifclose ||\n" +
		"exit ||\n"
}

// pxeExitInstructions is the exit_instructions closure (:313).
func pxeExitInstructions(machineID, interfaceID, state string) string {
	return pxeStateHeader(machineID, interfaceID, state) + pxeExitNotice +
		"sleep 5 ||\n" +
		"ifclose ||\n" +
		"exit ||\n"
}

// pxeExitInstructionsDpu is the exit_instructions_dpu closure (:329).
func pxeExitInstructionsDpu(machineID, interfaceID, state string) string {
	return pxeStateHeader(machineID, interfaceID, state) + pxeExitNotice +
		"sleep 5 ||\n" +
		"sanboot --no-describe --drive 0x80 ||\n" +
		"sanboot --no-describe --drive 0x81 ||\n" +
		"ifclose ||\n" +
		"exit ||\n"
}

// --- rows read by the script selection ---------------------------------------

// bootOverrideCustomPxe is db::machine_boot_override::find_optional
// (api-db machine_boot_override.rs:114), reduced to custom_pxe. found is false
// when no row exists.
func bootOverrideCustomPxe(ctx context.Context, q querier, interfaceID string) (customPxe *string, found bool, err error) {
	rows, err := q.QueryContext(ctx,
		"SELECT machine_interface_id, custom_pxe, custom_user_data FROM machine_boot_override WHERE machine_interface_id=$1",
		interfaceID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id string
		var pxe, userData sql.NullString
		if err := rows.Scan(&id, &pxe, &userData); err != nil {
			return nil, false, err
		}
		if n == 0 {
			customPxe = strPtr(pxe)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if n > 1 {
		return nil, false, &findOneManyResultsError{interfaceID}
	}
	return customPxe, n == 1, nil
}

// BlueField ComputerSystem ids (hw-identification nvidia_bluefield::SYSTEM_IDS).
var bluefieldSystemIDs = []string{"Bluefield", "BlueField_0"}

// exploredEndpointIsDpuByMAC is db::explored_endpoints::find_by_mac_address
// (api-db explored_endpoints.rs:1208) reduced to the first endpoint's
// `report.is_dpu()` (api-model site_explorer/mod.rs:1240). found is false when
// no endpoint reports the MAC. Core decodes the whole report; only
// Systems[0].Id is decoded here.
func exploredEndpointIsDpuByMAC(ctx context.Context, q querier, m mac) (isDpu, found bool, err error) {
	rows, err := q.QueryContext(ctx, `
        SELECT
            address, exploration_report, version, preingestion_state,
            waiting_for_explorer_refresh, exploration_requested, last_redfish_bmc_reset,
            last_ipmitool_bmc_reset, last_redfish_reboot, last_redfish_powercycle,
            pause_ingestion_and_poweron, pause_remediation, boot_interface_mac, boot_interface_id
        FROM explored_endpoints
        WHERE (
            jsonb_path_query_array(exploration_report, '$.Systems[*].EthernetInterfaces[*].MACAddress')
            ||
            jsonb_path_query_array(exploration_report, '$.Managers[*].EthernetInterfaces[*].MACAddress')
            ||
            jsonb_path_query_array(exploration_report, '$.Chassis[*].NetworkAdapters[*].PortMacAddresses[*]')
        ) @> to_jsonb(ARRAY[$1]);
        `, m.String())
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	var first *string
	for rows.Next() {
		var report string
		var skip [13]any
		if err := rows.Scan(&skip[0], &report, &skip[1], &skip[2], &skip[3], &skip[4], &skip[5], &skip[6],
			&skip[7], &skip[8], &skip[9], &skip[10], &skip[11], &skip[12]); err != nil {
			return false, false, err
		}
		if first == nil {
			first = &report
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	if first == nil {
		return false, false, nil
	}
	var report struct {
		Systems []struct {
			ID string `json:"Id"`
		} `json:"Systems"`
	}
	if err := json.Unmarshal([]byte(*first), &report); err != nil {
		return false, false, err
	}
	return len(report.Systems) > 0 && contains(bluefieldSystemIDs, report.Systems[0].ID), true, nil
}

// pxeMachine is the part of the machine snapshot the PXE path reads.
type pxeMachine struct {
	ID        string
	State     *managedHostState
	SysVendor *string // status.hardware_info.dmi_data.sys_vendor
}

// pxeFindMachine is db::machine::find_one with MachineSearchConfig::default()
// (api-db machine.rs:235, :565). A missing machine is (nil, nil). Core decodes
// the whole snapshot row; here only id, controller_state and the first
// topology's DMI data are decoded.
func pxeFindMachine(ctx context.Context, q querier, machineID string) (*pxeMachine, error) {
	rows, err := q.QueryContext(ctx, jsonMachineSnapshotQuery()+" WHERE TRUE AND m.id= $1", machineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var last *string
	for rows.Next() {
		var snapshot string
		if err := rows.Scan(&snapshot); err != nil {
			return nil, err
		}
		last = &snapshot // find_one pops the last row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if last == nil {
		return nil, nil
	}
	var row struct {
		ID              string          `json:"id"`
		ControllerState json.RawMessage `json:"controller_state"`
		Topology        []struct {
			Topology struct {
				DiscoveryData struct {
					Info struct {
						DmiData *struct {
							SysVendor string `json:"sys_vendor"`
						} `json:"dmi_data"`
					} `json:"Info"`
				} `json:"discovery_data"`
			} `json:"topology"`
		} `json:"topology"`
	}
	if err := json.Unmarshal([]byte(*last), &row); err != nil {
		return nil, err
	}
	machine := &pxeMachine{ID: row.ID}
	if machine.State, err = decodeManagedHostState(row.ControllerState); err != nil {
		return nil, err
	}
	if len(row.Topology) > 0 && row.Topology[0].Topology.DiscoveryData.Info.DmiData != nil {
		machine.SysVendor = &row.Topology[0].Topology.DiscoveryData.Info.DmiData.SysVendor
	}
	return machine, nil
}

// instanceFindByMachineID is db::instance::find_by_machine_id (api-db
// instance.rs:570) over find_id_by_machine_id (:558).
func instanceFindByMachineID(ctx context.Context, q querier, machineID string) (*pxeInstanceSnapshot, error) {
	var id string
	err := q.QueryRowContext(ctx, "SELECT id from instances WHERE machine_id = $1", machineID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return instanceFindByID(ctx, q, id)
}

// useCustomIpxeOnNextBoot is db::instance::use_custom_ipxe_on_next_boot
// (api-db instance.rs:831). No updated row is sqlx RowNotFound.
func useCustomIpxeOnNextBoot(ctx context.Context, q querier, machineID string, bootWithCustomIpxe bool) error {
	var updated string
	err := q.QueryRowContext(ctx,
		"UPDATE instances SET use_custom_pxe_on_boot=$1::bool WHERE machine_id=$2 RETURNING machine_id",
		bootWithCustomIpxe, machineID).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return errRowNotFound
	}
	return err
}

// pxeOperatingSystem is the part of db::operating_system::OperatingSystem
// (api-db operating_system.rs:118) the PXE path reads.
type pxeOperatingSystem struct {
	ID, Name, Type                                    string
	Description, Org, IpxeScript, IpxeTemplateID      *string
	IpxeParameters, IpxeArtifacts, IpxeDefinitionHash *string
}

// operatingSystemGet is db::operating_system::get (:172). A missing or deleted
// row is sqlx RowNotFound.
func operatingSystemGet(ctx context.Context, q querier, id string) (*pxeOperatingSystem, error) {
	var (
		os                                           pxeOperatingSystem
		description, org, userData, script, template sql.NullString
		parameters, artifacts, hash                  sql.NullString
		status                                       string
		isActive, allowOverride, phoneHome           bool
		created, updated, deleted                    any
	)
	err := q.QueryRowContext(ctx, "SELECT id, name, description, org, type, status, is_active, allow_override, "+
		"phone_home_enabled, user_data, created, updated, deleted, ipxe_script, ipxe_template_id, ipxe_parameters, "+
		"ipxe_artifacts, ipxe_definition_hash FROM operating_systems WHERE id = $1 AND deleted IS NULL", id).
		Scan(&os.ID, &os.Name, &description, &org, &os.Type, &status, &isActive, &allowOverride, &phoneHome,
			&userData, &created, &updated, &deleted, &script, &template, &parameters, &artifacts, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errRowNotFound
	}
	if err != nil {
		return nil, err
	}
	os.Description, os.Org, os.IpxeScript, os.IpxeTemplateID = strPtr(description), strPtr(org), strPtr(script), strPtr(template)
	os.IpxeParameters, os.IpxeArtifacts, os.IpxeDefinitionHash = strPtr(parameters), strPtr(artifacts), strPtr(hash)
	return &os, nil
}

// jsonAsStr is serde_json `Value::as_str`.
func jsonAsStr(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// jsonAsObject is serde_json `Value::as_object`.
func jsonAsObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false
	}
	return obj, true
}

// jsonAsArray is serde_json `Value::as_array`; ok is false for a non-array.
func jsonAsArray(text *string) ([]json.RawMessage, bool) {
	if text == nil {
		return nil, false
	}
	raw := bytes.TrimSpace([]byte(*text))
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, false
	}
	return list, true
}

// jsonOptStr is `obj.get(key).and_then(|v| v.as_str()).map(String::from)`.
func jsonOptStr(obj map[string]json.RawMessage, key string) *string {
	if s, ok := jsonAsStr(obj[key]); ok {
		return &s
	}
	return nil
}

// operatingSystemRowToIpxeScript is operating_system_row_to_ipxe_script
// (ipxe.rs:77).
func operatingSystemRowToIpxeScript(row *pxeOperatingSystem) (*ipxeScript, error) {
	if row.Type != osTypeTemplatedIpxe {
		return nil, internalf("operating_system %s has type %s, expected %s", row.ID, row.Type, osTypeTemplatedIpxe)
	}
	script := &ipxeScript{Name: row.Name, Description: row.Description, TenantID: row.Org}
	if row.IpxeTemplateID != nil {
		script.TemplateID = *row.IpxeTemplateID
	}
	if row.IpxeDefinitionHash != nil {
		script.Hash = *row.IpxeDefinitionHash
	}
	if list, ok := jsonAsArray(row.IpxeParameters); ok {
		for _, v := range list {
			obj, ok := jsonAsObject(v)
			if !ok {
				continue
			}
			name, ok := jsonAsStr(obj["name"])
			if !ok {
				continue
			}
			rawValue, ok := obj["value"]
			if !ok {
				continue
			}
			value, _ := jsonAsStr(rawValue)
			script.Parameters = append(script.Parameters, ipxeTemplateParameter{Name: name, Value: value})
		}
	}
	if list, ok := jsonAsArray(row.IpxeArtifacts); ok {
		for _, v := range list {
			obj, ok := jsonAsObject(v)
			if !ok {
				continue
			}
			// `as_i64`: integers only; anything else counts as 0.
			strategy := ipxeCacheAsNeeded
			if n, err := strconv.ParseInt(string(bytes.TrimSpace(obj["cache_strategy"])), 10, 64); err == nil {
				switch n {
				case 1:
					strategy = ipxeLocalOnly
				case 2:
					strategy = ipxeCachedOnly
				case 3:
					strategy = ipxeRemoteOnly
				}
			}
			name, ok := jsonAsStr(obj["name"])
			if !ok {
				continue
			}
			rawURL, ok := obj["url"]
			if !ok {
				continue
			}
			url, _ := jsonAsStr(rawURL)
			script.Artifacts = append(script.Artifacts, ipxeTemplateArtifact{
				Name: name, URL: url,
				SHA: jsonOptStr(obj, "sha"), AuthType: jsonOptStr(obj, "auth_type"), AuthToken: jsonOptStr(obj, "auth_token"),
				CachedURL: jsonOptStr(obj, "cached_url"), CacheStrategy: strategy,
			})
		}
	}
	return script, nil
}

// pxeRenderIpxeScript is render_ipxe_script (ipxe.rs:250).
func pxeRenderIpxeScript(script *ipxeScript, baseURL, console string) (string, error) {
	var reserved []ipxeTemplateParameter
	if templateReserved, ok := ipxeTemplateReservedParams(script.TemplateID); ok {
		declares := func(name string) bool {
			for _, p := range templateReserved {
				if ipxeToLower(p) == name {
					return true
				}
			}
			return false
		}
		if declares("base_url") {
			reserved = append(reserved, ipxeTemplateParameter{Name: "base_url", Value: baseURL})
		}
		if declares("console") {
			reserved = append(reserved, ipxeTemplateParameter{Name: "console", Value: console})
		}
	}
	out, err := ipxeRender(script, reserved)
	if err != nil {
		return "", internalf("failed to render iPXE script: %v", err)
	}
	return out, nil
}

// pxeOsImage is the part of OsImageAttributes (api-model storage.rs) the PXE
// path reads. create_volume is not stored; `FromRow for OsImage` (:159) sets
// it to false.
type pxeOsImage struct {
	SourceURL, Digest                                    string
	AuthType, AuthToken, RootfsID, RootfsLabel, BootDisk *string
	BootfsID, EfifsID                                    *string
	CreateVolume                                         bool
}

// osImageGet is db::os_image::get (api-db os_image.rs:55). A missing row is
// sqlx RowNotFound. As in `FromRow for OsImage`, a NULL capacity fails to
// decode. Core also parses organization_id as a TenantOrganizationId; that
// check is not ported.
func osImageGet(ctx context.Context, q querier, id string) (*pxeOsImage, error) {
	var (
		image                                              pxeOsImage
		rowID, organizationID                              string
		name, description, authType, authToken             sql.NullString
		rootfsID, rootfsLabel, bootDisk, bootfsID, efifsID sql.NullString
		status, statusMessage, createdAt, modifiedAt       any
		capacity                                           sql.NullInt64
	)
	err := q.QueryRowContext(ctx, "SELECT l.id, l.name, l.description, l.source_url, l.digest, l.organization_id, "+
		"l.auth_type, l.auth_token, l.rootfs_id, l.rootfs_label, l.boot_disk, l.bootfs_id, l.efifs_id, l.capacity, "+
		"l.status, l.status_message, l.created_at, l.modified_at FROM os_images AS l WHERE l.id = $1", id).
		Scan(&rowID, &name, &description, &image.SourceURL, &image.Digest, &organizationID, &authType, &authToken,
			&rootfsID, &rootfsLabel, &bootDisk, &bootfsID, &efifsID, &capacity, &status, &statusMessage,
			&createdAt, &modifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errRowNotFound
	}
	if err != nil {
		return nil, err
	}
	if !capacity.Valid {
		return nil, errors.New("os_images.capacity is NULL")
	}
	image.AuthType, image.AuthToken = strPtr(authType), strPtr(authToken)
	image.RootfsID, image.RootfsLabel, image.BootDisk = strPtr(rootfsID), strPtr(rootfsLabel), strPtr(bootDisk)
	image.BootfsID, image.EfifsID = strPtr(bootfsID), strPtr(efifsID)
	return &image, nil
}

// --- script selection (ipxe.rs:288) ------------------------------------------

// pxeInstructions is PxeInstructions::get_pxe_instructions.
func pxeInstructions(ctx context.Context, tx *sql.Tx, interfaceID string, arch pb.MachineArchitecture, product *string) (string, error) {
	console := "ttyS0"
	qcowImagerURL := "chain ${base-url}/internal/x86_64/qcow-imager.efi loglevel=7 console=tty0 pci=realloc=off "
	iface, err := interfaceFindOne(ctx, tx, interfaceID)
	if err != nil {
		return "", err
	}

	// A boot override with a custom_pxe replaces everything else.
	customPxe, _, err := bootOverrideCustomPxe(ctx, tx, interfaceID)
	if err != nil {
		return "", err
	}
	if customPxe != nil {
		return *customPxe, nil
	}

	if iface.MachineID == nil {
		// FORGE-7330: a BlueField product string is enough to boot a DPU.
		if product != nil && strings.Contains(asciiLower(*product), "bluefield") {
			if arch == pb.MachineArchitecture_ARM {
				return pxeInstructionForArch(arch, interfaceID, iface.MAC, console, machineTypeDpu), nil
			}
			// "Unsupported DPU type": Core logs a warning and continues.
		}
		isDpu, found, err := exploredEndpointIsDpuByMAC(ctx, tx, iface.MAC)
		if err != nil {
			return "", err
		}
		if !found {
			return pxeUnknownHostInstructions, nil
		}
		machineType := byte(machineTypePredictedHost)
		if arch == pb.MachineArchitecture_ARM {
			if isDpu {
				machineType = machineTypeDpu
			} else {
				console = "ttyAMA0"
			}
		}
		return pxeInstructionForArch(arch, interfaceID, iface.MAC, console, machineType), nil
	}
	machineID := *iface.MachineID

	machine, err := pxeFindMachine(ctx, tx, machineID)
	if err != nil {
		return "", invalidArg("get machine failed, error: %v", err)
	}
	if machine == nil {
		return "", invalidArg("invalid machine id. not found in db")
	}
	state := machine.State
	machineType := machineIDType(machine.ID)

	// DPUs boot twice during initial discovery; the second boot, which
	// enables HBN, is served while the DPU waits for the network install.
	if machineType == machineTypeDpu {
		if reprov := state.reprovisionState(machine.ID); reprov != nil &&
			(reprov.v.name == "FirmwareUpgrade" || reprov.v.name == "WaitingForNetworkInstall") {
			return pxeInstructionForArch(arch, interfaceID, iface.MAC, console, machineType), nil
		}
		if state.tag == "dpuinit" {
			dpuState, ok := state.dpuStates[machine.ID]
			if !ok {
				// CarbideError::MissingDpu
				return "", status.Errorf(codes.Internal, "DPU %s is missing from host snapshot", machineID)
			}
			if dpuState.v.name == "Init" {
				return pxeInstructionForArch(arch, interfaceID, iface.MAC, console, machineType), nil
			}
		}
		text, err := state.display()
		if err != nil {
			return "", err
		}
		return pxeExitInstructionsDpu(machineID, interfaceID, text), nil
	}

	if arch == pb.MachineArchitecture_ARM {
		console = "ttyAMA0"
		qcowImagerURL = "chain ${base-url}/internal/aarch64/qcow-imager.efi loglevel=7 console=tty0 pci=realloc=off "
	} else if machine.SysVendor != nil && (*machine.SysVendor == "Lenovo" || *machine.SysVendor == "Supermicro") {
		console = "ttyS1"
	}

	archScript := func() (string, error) {
		return pxeInstructionForArch(arch, interfaceID, iface.MAC, console, machineType), nil
	}
	errorScript := func() (string, error) {
		text, err := state.display()
		if err != nil {
			return "", err
		}
		return pxeErrorInstructions(machineID, interfaceID, text), nil
	}
	exitScript := func() (string, error) {
		text, err := state.display()
		if err != nil {
			return "", err
		}
		return pxeExitInstructions(machineID, interfaceID, text), nil
	}

	switch state.tag {
	case "ready", "hostinit", "decommissioning", "bootconfiguring", "nicfirmwareupdating", "bomvalidating",
		"waitingforcleanup", "hostreprovision",
		// ValidationState has the single variant MachineValidation.
		"validation":
		return archScript()
	case "measuring":
		var measuring string
		if json.Unmarshal(state.fields["measuring_state"], &measuring) == nil && measuring == "waitingformeasurements" {
			return archScript()
		}
		return errorScript()
	case "failed":
		cause, _, err := state.failureCause()
		if err != nil {
			return "", err
		}
		if cause == "Discovery" || cause == "NVMECleanFailed" || cause == "MachineValidation" {
			return archScript()
		}
		return errorScript()
	case "assigned":
		switch state.instance.v.name {
		case "BootingWithDiscoveryImage", "HostReprovision":
			return archScript()
		case "Ready":
		default:
			return errorScript()
		}
	default:
		return errorScript()
	}

	// Assigned{Ready}
	instance, err := instanceFindByMachineID(ctx, tx, machineID)
	if err != nil {
		return "", err
	}
	if instance == nil {
		return "", notFound("machine", machineID)
	}
	if !instance.EveryBoot && !instance.UseCustomPxeOnBoot {
		return exitScript()
	}
	retryOnFailure := instance.UseCustomPxeOnBoot

	// Clear the flag now that this one-time request is being served.
	if retryOnFailure {
		if err := useCustomIpxeOnNextBoot(ctx, tx, instance.MachineID, false); err != nil {
			return "", err
		}
	}

	var provisioningScript string
	switch instance.Variant {
	case osVariantIpxe:
		tenantIpxe := instance.IpxeScript
		vendorSerialConsole := " console=" + console
		if !strings.Contains(tenantIpxe, vendorSerialConsole) {
			// insert the serial console before any other console= argument
			if x := strings.Index(tenantIpxe, " console="); x >= 0 {
				tenantIpxe = tenantIpxe[:x] + vendorSerialConsole + tenantIpxe[x:]
			}
		}
		provisioningScript = tenantIpxe
	case osVariantOperatingSystemID:
		row, err := operatingSystemGet(ctx, tx, instance.VariantID)
		if err != nil {
			return "", err
		}
		if row.Type == osTypeTemplatedIpxe {
			script, err := operatingSystemRowToIpxeScript(row)
			if err != nil {
				return "", err
			}
			if provisioningScript, err = pxeRenderIpxeScript(script, "${base-url}", console); err != nil {
				return "", err
			}
		} else if row.IpxeScript != nil {
			provisioningScript = *row.IpxeScript
		}
	case osVariantOsImage:
		image, err := osImageGet(ctx, tx, instance.VariantID)
		if err != nil {
			return "", err
		}
		if image.CreateVolume {
			// a block storage os image boots from its snapshot volume
			if provisioningScript, err = exitScript(); err != nil {
				return "", err
			}
			break
		}
		script := qcowImagerURL + " console=" + console + ",115200 image_url=" + image.SourceURL +
			" image_sha=" + image.Digest
		for _, arg := range []struct {
			name  string
			value *string
		}{
			{"image_auth_token", image.AuthToken}, {"image_auth_type", image.AuthType},
			{"rootfs_uuid", image.RootfsID}, {"rootfs_label", image.RootfsLabel}, {"image_disk", image.BootDisk},
			{"bootfs_uuid", image.BootfsID}, {"efifs_uuid", image.EfifsID},
		} {
			if arg.value != nil {
				script += " " + arg.name + "=" + *arg.value
			}
		}
		if instance.UserData != nil {
			script += " ds=nocloud-net;s=${tenant-cloudinit-url}"
		}
		provisioningScript = script + "\r\nboot"
	case osVariantExternal:
		// The DHCP option set's boot URL replaces NICo's iPXE, so a host
		// that still reaches NICo boots from disk.
		if provisioningScript, err = exitScript(); err != nil {
			return "", err
		}
	}

	if retryOnFailure {
		return "set nico-retry-provisioning 1\n" + provisioningScript, nil
	}
	return provisioningScript, nil
}

// asciiLower is Rust `str::to_ascii_lowercase`.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// --- handler -----------------------------------------------------------------

// GetPxeInstructions ports get_pxe_instructions (handlers/pxe.rs:31). Address
// ownership and the instructions are resolved in one transaction.
func (s *Server) GetPxeInstructions(ctx context.Context, req *pb.PxeInstructionRequest) (*pb.PxeInstructions, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, dbErr(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// `TryFrom<rpc::PxeInstructionRequest>` (ipxe.rs:52).
	arch := req.GetArch()
	if arch != pb.MachineArchitecture_ARM && arch != pb.MachineArchitecture_X86 {
		return nil, invalidArg("argument is invalid: Unknown arch received.")
	}
	if req.ClientIp == nil {
		return nil, invalidArg("argument client_ip is missing")
	}
	clientIP, ok := parseIP(*req.ClientIp)
	if !ok {
		return nil, invalidArg("argument is invalid: Failed parsing client_ip '%s': invalid IP address syntax", *req.ClientIp)
	}

	iface, err := resolveMachineInterface(ctx, tx, clientIP)
	if err != nil {
		return nil, coreStatus(err)
	}

	script, err := pxeInstructions(ctx, tx, iface.ID, arch, req.Product)
	if err != nil {
		return nil, coreStatus(err)
	}

	// Interfaces on the static-assignments segment get URL overrides so that
	// external hosts can reach the PXE and API services.
	out := &pb.PxeInstructions{PxeScript: script}
	segment, err := staticAssignmentsSegment(ctx, tx)
	if err != nil {
		return nil, coreStatus(err)
	}
	if segment != nil && iface.SegmentID == segment.ID {
		out.ApiUrlOverride = s.cfg.ExternalAPIURL
		out.PxeUrlOverride = s.cfg.ExternalPxeURL
		out.StaticPxeUrlOverride = s.cfg.ExternalStaticPxeURL
		if out.StaticPxeUrlOverride == nil {
			out.StaticPxeUrlOverride = s.cfg.ExternalPxeURL
		}
	}

	committed = true
	if err := tx.Commit(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}
