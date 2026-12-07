package componentmanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/rms"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// This file is the NV switch part of crates/component-manager/src/rms.rs:
// RmsBackend as NvSwitchManager for the operations the switch state
// controller, the rack state handler and the preingestion manager call.
//
// Not ported (the Rust function is named where a caller would reach it):
// power control, firmware (queue_firmware_updates, get_firmware_status,
// list_firmware_bundles, firmware inventory and jobs), the resets
// (reset_bmc, batch_reset_sdn_factory_default,
// batch_reset_switch_factory_default and their status reads), and the power
// shelf and compute tray backends.

// rmsIdentityLookupError is RMS_IDENTITY_LOOKUP_ERROR (rms.rs:190).
const rmsIdentityLookupError = "could not resolve RMS identity from database"

// switchBmcPort is SWITCH_BMC_PORT (rms.rs:3146).
const switchBmcPort uint32 = 443

// RmsCapability is the part of a rack capability block
// (model::rack_type::RackCapability*) an RMS node descriptor reads.
type RmsCapability struct {
	Vendor     *string
	Attributes map[string]string
}

// RmsRackProfile is the part of model::rack_type::RackProfile an RMS node
// descriptor reads.
type RmsRackProfile struct {
	ProductFamily *string
	Attributes    map[string]string
	Compute       RmsCapability
	Switch        RmsCapability
	PowerShelf    RmsCapability
}

// rmsIdentity is RmsIdentity (rms.rs:100).
type rmsIdentity struct {
	nodeID        string
	rackID        string
	rackProfileID *string
}

// rmsNodeRole is RmsNodeRole (crates/rack/src/rms_node_type.rs:63).
type rmsNodeRole int

const (
	rmsRoleCompute rmsNodeRole = iota
	rmsRoleSwitch
	rmsRolePowerShelf
)

// descriptorValue is RmsNodeRole::descriptor_value.
func (r rmsNodeRole) descriptorValue() string {
	switch r {
	case rmsRoleCompute:
		return "compute"
	case rmsRoleSwitch:
		return "switch"
	default:
		return "power_shelf"
	}
}

// label is RmsNodeRole::label.
func (r rmsNodeRole) label() string {
	switch r {
	case rmsRoleCompute:
		return "compute"
	case rmsRoleSwitch:
		return "switch"
	default:
		return "power shelf"
	}
}

// rmsNodeIdentity is RmsNodeIdentity (rms_node_type.rs:96).
type rmsNodeIdentity struct {
	legacyNodeType *int32
	nodeDescriptor map[string]string
}

// applyToNodeInfo is RmsNodeIdentity::apply_to_node_info.
func (i rmsNodeIdentity) applyToNodeInfo(node *rms.NodeInfo) {
	node.Type = i.legacyNodeType
	attributes := make(map[string]string, len(i.nodeDescriptor))
	for key, value := range i.nodeDescriptor {
		attributes[key] = value
	}
	node.NodeDescriptor = &rms.NodeDescriptor{Attributes: attributes}
}

// normalizeDescriptorValue is normalize_descriptor_value
// (rms_node_type.rs:372).
func normalizeDescriptorValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.NewReplacer(" ", "", "-", "", "_", "").Replace(value)
}

// legacyNodeType is legacy_node_type (rms_node_type.rs:325).
func legacyNodeType(role rmsNodeRole, productFamily, vendor string) *int32 {
	type key struct {
		role           rmsNodeRole
		family, vendor string
	}
	known := map[key]int32{
		{rmsRoleCompute, "gb200", "nvidia"}:    rms.NodeTypeComputeGb200Nvidia,
		{rmsRoleCompute, "gb300", "nvidia"}:    rms.NodeTypeComputeGb300Nvidia,
		{rmsRoleCompute, "gb300", "lenovo"}:    rms.NodeTypeComputeGb300Lenovo,
		{rmsRoleCompute, "vrnvl72", "nvidia"}:  rms.NodeTypeComputeVrnvl72Nvidia,
		{rmsRoleSwitch, "gb200", "nvidia"}:     rms.NodeTypeSwitchGb200Nvidia,
		{rmsRoleSwitch, "gb300", "nvidia"}:     rms.NodeTypeSwitchGb300Nvidia,
		{rmsRoleSwitch, "vrnvl72", "nvidia"}:   rms.NodeTypeSwitchVrnvl72Nvidia,
		{rmsRolePowerShelf, "gb200", "liteon"}: rms.NodeTypePowershelfGb200Liteon,
		{rmsRolePowerShelf, "gb200", "delta"}:  rms.NodeTypePowershelfGb200Delta,
		{rmsRolePowerShelf, "gb300", "liteon"}: rms.NodeTypePowershelfGb300Liteon,
		{rmsRolePowerShelf, "gb300", "delta"}:  rms.NodeTypePowershelfGb300Delta,
	}
	if nodeType, ok := known[key{role, normalizeDescriptorValue(productFamily), normalizeDescriptorValue(vendor)}]; ok {
		return &nodeType
	}
	return nil
}

// nodeIdentityForProfile is node_identity_for_profile
// (rms_node_type.rs:262). The error text is NodeDescriptorError's Display.
func nodeIdentityForProfile(profile RmsRackProfile, role rmsNodeRole) (rmsNodeIdentity, error) {
	if profile.ProductFamily == nil || *profile.ProductFamily == "" {
		return rmsNodeIdentity{}, fmt.Errorf("rack profile does not identify an RMS product family")
	}
	productFamily := *profile.ProductFamily

	// vendor_and_attributes_for_role
	capability := profile.Compute
	switch role {
	case rmsRoleSwitch:
		capability = profile.Switch
	case rmsRolePowerShelf:
		capability = profile.PowerShelf
	}
	vendor := ""
	if capability.Vendor != nil {
		vendor = strings.TrimSpace(*capability.Vendor)
	}
	if vendor == "" {
		return rmsNodeIdentity{}, fmt.Errorf("rack profile does not identify an RMS %s vendor", role.label())
	}

	// Rack attributes, then role attributes, then the generated fields.
	attributes := map[string]string{}
	for key, value := range profile.Attributes {
		attributes[key] = value
	}
	for key, value := range capability.Attributes {
		attributes[key] = value
	}
	attributes["role"] = role.descriptorValue()
	attributes["vendor"] = vendor
	attributes["product_family"] = productFamily

	return rmsNodeIdentity{
		legacyNodeType: legacyNodeType(role, productFamily, vendor),
		nodeDescriptor: attributes,
	}, nil
}

// resolvedRmsNode is ResolvedRmsNode (rms.rs:134).
type resolvedRmsNode struct {
	identity     rmsIdentity
	nodeIdentity rmsNodeIdentity
}

// RmsBackend is rms::RmsBackend as Core's `nv_switch` backend
// (component_manager.rs:820): the RMS client, the database and the rack
// profiles.
type RmsBackend struct {
	client       rms.API
	db           *sql.DB
	rackProfiles map[string]RmsRackProfile
}

var (
	_ Manager     = (*RmsBackend)(nil)
	_ RackManager = (*RmsBackend)(nil)
)

// NewRmsBackend is RmsBackend::new (rms.rs:1476).
func NewRmsBackend(client rms.API, db *sql.DB, rackProfiles map[string]RmsRackProfile) *RmsBackend {
	return &RmsBackend{client: client, db: db, rackProfiles: rackProfiles}
}

// NvSwitchName is NvSwitchManager::name (rms.rs:4134).
func (b *RmsBackend) NvSwitchName() string { return "rms" }

// SupportsPasswordRotation is NvSwitchManager::supports_password_rotation
// (rms.rs:4151).
func (b *RmsBackend) SupportsPasswordRotation() bool { return true }

// rackProfile is RmsBackend::rack_profile (rms.rs:2068).
func (b *RmsBackend) rackProfile(identity rmsIdentity) (RmsRackProfile, *Error) {
	if identity.rackProfileID == nil {
		return RmsRackProfile{}, NewError(ErrInvalidArgument,
			"rack %s has no rack_profile_id for RMS node descriptor resolution", identity.rackID)
	}
	profile, ok := b.rackProfiles[*identity.rackProfileID]
	if !ok {
		return RmsRackProfile{}, NewError(ErrInvalidArgument,
			"rack profile %s is not configured for RMS node descriptor resolution", *identity.rackProfileID)
	}
	return profile, nil
}

// resolveSwitchNode is RmsBackend::resolve_switch_or_power_shelf_node
// (rms.rs:2089) for the Switch role. The error is Core's String.
func (b *RmsBackend) resolveSwitchNode(identities map[nettype.MAC]rmsIdentity, deviceMac nettype.MAC) (resolvedRmsNode, error) {
	identity, ok := identities[deviceMac]
	if !ok {
		return resolvedRmsNode{}, fmt.Errorf("%s", rmsIdentityLookupError)
	}
	profile, cmErr := b.rackProfile(identity)
	if cmErr != nil {
		return resolvedRmsNode{}, fmt.Errorf("%s", cmErr.Error())
	}
	nodeIdentity, err := nodeIdentityForProfile(profile, rmsRoleSwitch)
	if err != nil {
		return resolvedRmsNode{}, err
	}
	return resolvedRmsNode{identity: identity, nodeIdentity: nodeIdentity}, nil
}

// findSwitchRmsIdentitiesByMacs is db::switch::find_rms_identities_by_macs
// (crates/api-db/src/switch.rs:1335).
const findSwitchRmsIdentitiesByMacs = `
        SELECT
            s.id::text,
            s.bmc_mac_address,
            s.rack_id,
            r.rack_profile_id
        FROM switches s
        LEFT JOIN racks r ON r.id = s.rack_id
        WHERE s.bmc_mac_address = ANY($1)
    `

// resolveSwitchIdentities is resolve_switch_identities (rms.rs:2347).
func resolveSwitchIdentities(ctx context.Context, q Querier, macs []nettype.MAC) (map[nettype.MAC]rmsIdentity, *Error) {
	rows, err := namedRows(ctx, q, "switch::find_rms_identities_by_macs", findSwitchRmsIdentitiesByMacs, hwList(macs))
	if err != nil {
		return nil, NewError(ErrInternal, "failed to resolve switch RMS identities: %s", err)
	}
	identities := make(map[nettype.MAC]rmsIdentity, len(rows))
	for _, row := range rows {
		mac, err := optMAC(row["bmc_mac_address"])
		if err != nil || mac == nil {
			return nil, NewError(ErrInternal, "failed to resolve switch RMS identities: bmc_mac_address: %v", err)
		}
		rackID, ok := text(row["rack_id"])
		if !ok {
			slog.Warn("switch has no rack_id, skipping", "bmc_mac_address", mac.String())
			continue
		}
		id, _ := text(row["id"])
		identities[*mac] = rmsIdentity{nodeID: id, rackID: rackID, rackProfileID: optText(row["rack_profile_id"])}
	}
	return identities, nil
}

// findSwitchIdsByBmcMacs is db::switch::find_ids_by_bmc_macs (switch.rs:1306).
const findSwitchIdsByBmcMacs = `
        SELECT s.bmc_mac_address, s.id, s.rack_id
        FROM switches s
        WHERE s.bmc_mac_address = ANY($1)
    `

// findExpectedSwitchRmsIdentitiesByBmcMacs is
// db::expected_switch::find_rms_identities_by_bmc_macs
// (expected_switch.rs:636).
const findExpectedSwitchRmsIdentitiesByBmcMacs = `
        SELECT
            es.bmc_mac_address AS bmc_mac_address,
            es.rack_id AS rack_id,
            COALESCE(r.rack_profile_id, er.rack_profile_id) AS rack_profile_id
        FROM expected_switches es
        LEFT JOIN racks r ON r.id = es.rack_id
        LEFT JOIN expected_racks er ON er.rack_id = es.rack_id
        WHERE es.bmc_mac_address = ANY($1)
          AND es.rack_id IS NOT NULL
    `

// resolvePreIngestionSwitchIdentities is
// resolve_pre_ingestion_switch_identities (rms.rs:2385): the BMC MAC is the
// RMS node id of a switch that has no `switches` row yet.
func resolvePreIngestionSwitchIdentities(ctx context.Context, q Querier, macs []nettype.MAC) (map[nettype.MAC]rmsIdentity, *Error) {
	identities := map[nettype.MAC]rmsIdentity{}
	if len(macs) == 0 {
		return identities, nil
	}
	rows, err := namedRows(ctx, q, "expected_switch::find_rms_identities_by_bmc_macs", findExpectedSwitchRmsIdentitiesByBmcMacs, hwList(macs))
	if err != nil {
		return nil, NewError(ErrInternal, "failed to resolve pre-ingestion switch RMS identities: %s", err)
	}
	for _, row := range rows {
		mac, err := optMAC(row["bmc_mac_address"])
		if err != nil || mac == nil {
			return nil, NewError(ErrInternal, "failed to resolve pre-ingestion switch RMS identities: bmc_mac_address: %v", err)
		}
		rackID, _ := text(row["rack_id"])
		identities[*mac] = rmsIdentity{nodeID: mac.String(), rackID: rackID, rackProfileID: optText(row["rack_profile_id"])}
	}
	return identities, nil
}

// findHostnamesByMacAddresses is
// db::machine_interface::find_hostnames_by_mac_addresses
// (machine_interface.rs:689).
const findHostnamesByMacAddresses = `
        SELECT
            mi.mac_address,
            CASE
                WHEN d.name IS NOT NULL AND d.name <> '' THEN mi.hostname || '.' || d.name
                ELSE mi.hostname
            END AS hostname
        FROM machine_interfaces mi
        LEFT JOIN domains d ON d.id = mi.domain_id
        WHERE mi.mac_address = ANY($1)
          AND mi.hostname <> ''
    `

// resolveSwitchMachineInterfaceHostnames is
// resolve_switch_machine_interface_hostnames (rms.rs:3248).
func resolveSwitchMachineInterfaceHostnames(ctx context.Context, q Querier, endpoints []SwitchEndpoint) (map[nettype.MAC]string, *Error) {
	hostnames := map[nettype.MAC]string{}
	var lookup []nettype.MAC
	for _, ep := range endpoints {
		if ep.NvosHostName != nil && *ep.NvosHostName != "" {
			hostnames[ep.NvosMac] = *ep.NvosHostName
		} else {
			lookup = append(lookup, ep.NvosMac)
		}
	}
	sort.Slice(lookup, func(i, j int) bool { return slices.Compare(lookup[i][:], lookup[j][:]) < 0 })
	lookup = slices.Compact(lookup)

	if len(lookup) > 0 {
		rows, err := namedRows(ctx, q, findHostnamesByMacAddresses, findHostnamesByMacAddresses, hwList(lookup))
		if err != nil {
			return nil, NewError(ErrInternal, "failed to resolve switch machine interface hostnames: %s", err)
		}
		for _, row := range rows {
			mac, err := optMAC(row["mac_address"])
			if err != nil || mac == nil {
				return nil, NewError(ErrInternal, "failed to resolve switch machine interface hostnames: mac_address: %v", err)
			}
			if hostname, ok := text(row["hostname"]); ok && hostname != "" {
				hostnames[*mac] = hostname
			}
		}
	}
	return hostnames, nil
}

func hostnameFor(hostnames map[nettype.MAC]string, mac nettype.MAC) *string {
	if hostname, ok := hostnames[mac]; ok {
		return &hostname
	}
	return nil
}

// credentialsToRms is credentials_to_rms (rms.rs:3152).
func credentialsToRms(creds secrets.Credentials) *rms.Credentials {
	return &rms.Credentials{UserPass: &rms.UsernamePassword{Username: creds.Username, Password: creds.Password}}
}

// buildSwitchNodeInfo is build_switch_node_info (rms.rs:3164).
func buildSwitchNodeInfo(ep SwitchEndpoint, resolved resolvedRmsNode, nvosHostName *string) rms.NodeInfo {
	node := rms.NodeInfo{
		NodeID: resolved.identity.nodeID,
		RackID: resolved.identity.rackID,
		BmcEndpoint: &rms.Endpoint{
			Interface:   &rms.NetworkInterface{IPAddress: ep.BmcIP.String(), MacAddress: ep.BmcMac.String()},
			Port:        switchBmcPort,
			Credentials: credentialsToRms(ep.BmcCredentials),
		},
		HostEndpoint: &rms.Endpoint{
			Interface:   &rms.NetworkInterface{IPAddress: ep.NvosIP.String(), MacAddress: ep.NvosMac.String(), HostName: nvosHostName},
			Port:        0,
			Credentials: credentialsToRms(ep.NvosCredentials),
		},
	}
	resolved.nodeIdentity.applyToNodeInfo(&node)
	return node
}

// buildSwitchPasswordRotationNodeInfo is
// build_switch_password_rotation_node_info (rms.rs:3204): the host-only
// node, without the BMC endpoint and its credentials.
func buildSwitchPasswordRotationNodeInfo(ep SwitchEndpoint, resolved resolvedRmsNode, nvosHostName *string) rms.NodeInfo {
	node := buildSwitchNodeInfo(ep, resolved, nvosHostName)
	node.BmcEndpoint = nil
	return node
}

// buildSwitchCertificateNodeInfo is build_switch_certificate_node_info
// (rms.rs:3221).
func buildSwitchCertificateNodeInfo(endpoint SwitchCertificateEndpoint, resolved resolvedRmsNode) rms.NodeInfo {
	node := rms.NodeInfo{
		NodeID: resolved.identity.nodeID,
		RackID: resolved.identity.rackID,
		HostEndpoint: &rms.Endpoint{
			Interface:   &rms.NetworkInterface{IPAddress: endpoint.NvosIP.String(), MacAddress: endpoint.NvosMac.String(), HostName: endpoint.NvosHostName},
			Port:        0,
			Credentials: credentialsToRms(endpoint.NvosCredentials),
		},
	}
	resolved.nodeIdentity.applyToNodeInfo(&node)
	return node
}

// fromRmsError is `ComponentManagerError::from(RackManagerError)`
// (error.rs:68).
func fromRmsError(err error) *Error {
	if rms.IsTLSError(err) {
		return NewError(ErrUnavailable, "%s", strings.TrimPrefix(err.Error(), "TLS client error: "))
	}
	return NewError(ErrStatus, "%s", strings.TrimPrefix(err.Error(), "The connection or API call to the Rack Manager server returned "))
}

// resolveScaleUpFabricNodes is RmsBackend::resolve_scale_up_fabric_nodes
// (rms.rs:2132).
func (b *RmsBackend) resolveScaleUpFabricNodes(ctx context.Context, endpoints []SwitchEndpoint) ([]rms.NodeInfo, *Error) {
	macs := make([]nettype.MAC, len(endpoints))
	for i, endpoint := range endpoints {
		macs[i] = endpoint.BmcMac
	}
	identities, cmErr := resolveSwitchIdentities(ctx, b.db, macs)
	if cmErr != nil {
		return nil, cmErr
	}
	hostnames, cmErr := resolveSwitchMachineInterfaceHostnames(ctx, b.db, endpoints)
	if cmErr != nil {
		return nil, cmErr
	}
	nodes := make([]rms.NodeInfo, 0, len(endpoints))
	for _, endpoint := range endpoints {
		resolved, err := b.resolveSwitchNode(identities, endpoint.BmcMac)
		if err != nil {
			return nil, NewError(ErrInternal, "%s", err)
		}
		nodes = append(nodes, buildSwitchNodeInfo(endpoint, resolved, hostnameFor(hostnames, endpoint.NvosMac)))
	}
	return nodes, nil
}

// resolveSwitchCertificateNodes is
// RmsBackend::resolve_switch_certificate_nodes (rms.rs:2163).
func (b *RmsBackend) resolveSwitchCertificateNodes(ctx context.Context, endpoints []SwitchCertificateEndpoint) ([]rms.NodeInfo, *Error) {
	macs := make([]nettype.MAC, len(endpoints))
	for i, endpoint := range endpoints {
		macs[i] = endpoint.BmcMac
	}
	identities, cmErr := resolveSwitchIdentities(ctx, b.db, macs)
	if cmErr != nil {
		return nil, cmErr
	}
	nodes := make([]rms.NodeInfo, 0, len(endpoints))
	for _, endpoint := range endpoints {
		resolved, err := b.resolveSwitchNode(identities, endpoint.BmcMac)
		if err != nil {
			return nil, NewError(ErrInternal, "%s", err)
		}
		nodes = append(nodes, buildSwitchCertificateNodeInfo(endpoint, resolved))
	}
	return nodes, nil
}

// rmsSwitchLocationValue is rms_switch_location_value (rms.rs:3907):
// outOfRange is Core's Err.
func rmsSwitchLocationValue(value *uint32) (out *int32, outOfRange bool) {
	if value == nil {
		return nil, false
	}
	if *value > math.MaxInt32 {
		return nil, true
	}
	v := int32(*value)
	return &v, false
}

// classifyRmsSwitchSlotAndTray is classify_rms_switch_slot_and_tray
// (rms.rs:3916).
func classifyRmsSwitchSlotAndTray(details *rms.NodeDeviceInfo) (slotNumber, trayIndex *int32, errText *string) {
	if details == nil {
		text := "RMS returned no device info"
		return nil, nil, &text
	}
	slotNumber, slotOut := rmsSwitchLocationValue(details.SlotNumber)
	trayIndex, trayOut := rmsSwitchLocationValue(details.TrayIndex)
	var text string
	switch {
	case slotOut && trayOut:
		text = "RMS returned slot_number and tray_index outside the supported range"
	case slotOut:
		text = "RMS returned slot_number outside the supported range"
	case trayOut:
		text = "RMS returned tray_index outside the supported range"
	default:
		return slotNumber, trayIndex, nil
	}
	return slotNumber, trayIndex, &text
}

// GetSlotAndTray is NvSwitchManager::get_slot_and_tray (rms.rs:4627).
func (b *RmsBackend) GetSlotAndTray(ctx context.Context, endpoints []SwitchEndpoint) ([]SwitchSlotAndTrayResult, error) {
	macs := make([]nettype.MAC, len(endpoints))
	for i, ep := range endpoints {
		macs[i] = ep.BmcMac
	}
	ids, cmErr := resolveSwitchIdentities(ctx, b.db, macs)
	if cmErr != nil {
		return nil, cmErr
	}
	results := make([]SwitchSlotAndTrayResult, 0, len(endpoints))
	hostnames, cmErr := resolveSwitchMachineInterfaceHostnames(ctx, b.db, endpoints)
	if cmErr != nil {
		return nil, cmErr
	}

	for _, ep := range endpoints {
		failed := func(text string) {
			results = append(results, SwitchSlotAndTrayResult{BmcMac: ep.BmcMac, Error: &text})
		}
		resolved, err := b.resolveSwitchNode(ids, ep.BmcMac)
		if err != nil {
			failed(err.Error())
			continue
		}
		device := buildSwitchNodeInfo(ep, resolved, hostnameFor(hostnames, ep.NvosMac))
		info, err := b.client.BatchGetNodeDeviceInfo(ctx, &rms.BatchGetNodeDeviceInfoRequest{
			Nodes: &rms.NodeSet{Nodes: []rms.NodeInfo{device}},
		})
		if err != nil {
			slog.Warn("RMS get slot and tray failed for switch", "bmc_mac_address", ep.BmcMac.String(), "error", err)
			failed(err.Error())
			continue
		}
		if info.Status != rms.ReturnCodeSuccess {
			summary := info.Message
			if summary == "" {
				summary = fmt.Sprintf("status %d", info.Status)
			}
			failed(summary)
			continue
		}
		var first *rms.NodeDeviceInfo
		if len(info.NodeDeviceDetails) > 0 {
			first = &info.NodeDeviceDetails[0]
		}
		slotNumber, trayIndex, errText := classifyRmsSwitchSlotAndTray(first)
		results = append(results, SwitchSlotAndTrayResult{BmcMac: ep.BmcMac, SlotNumber: slotNumber, TrayIndex: trayIndex, Error: errText})
	}
	return results, nil
}

// ConfigureSwitchCertificate is NvSwitchManager::configure_switch_certificate
// (rms.rs:4716). A nil services is Core's None.
func (b *RmsBackend) ConfigureSwitchCertificate(ctx context.Context, endpoint SwitchEndpoint, domainName *string, services []int32) (string, error) {
	ids, cmErr := resolveSwitchIdentities(ctx, b.db, []nettype.MAC{endpoint.BmcMac})
	if cmErr != nil {
		return "", cmErr
	}
	resolved, err := b.resolveSwitchNode(ids, endpoint.BmcMac)
	if err != nil {
		return "", NewError(ErrInternal, "%s", err)
	}
	hostnames, cmErr := resolveSwitchMachineInterfaceHostnames(ctx, b.db, []SwitchEndpoint{endpoint})
	if cmErr != nil {
		return "", cmErr
	}
	device := buildSwitchNodeInfo(endpoint, resolved, hostnameFor(hostnames, endpoint.NvosMac))
	nodeID := device.NodeID
	return rmsConfigureSwitchCertificate(ctx, b.client, []rms.NodeInfo{device}, &nodeID, domainName, services)
}

// BatchConfigureSwitchCertificate is
// NvSwitchManager::batch_configure_switch_certificate (rms.rs:4760).
func (b *RmsBackend) BatchConfigureSwitchCertificate(ctx context.Context, endpoints []SwitchCertificateEndpoint, domainName *string, services []int32) (string, error) {
	if len(endpoints) == 0 {
		return "", NewError(ErrRejectedBeforeDispatch, "switch certificate configuration requires at least one endpoint")
	}
	// Node resolution completes before RMS receives the mutation, so a
	// preparation failure is safe for the rack controller to retry.
	nodes, cmErr := b.resolveSwitchCertificateNodes(ctx, endpoints)
	if cmErr != nil {
		return "", NewError(ErrRejectedBeforeDispatch, "%s", cmErr.Error())
	}
	return rmsConfigureSwitchCertificate(ctx, b.client, nodes, nil, domainName, services)
}

// GetConfigureSwitchCertificateJobStatus is
// NvSwitchManager::get_configure_switch_certificate_job_status (rms.rs:4791).
func (b *RmsBackend) GetConfigureSwitchCertificateJobStatus(ctx context.Context, jobID string) (ConfigureSwitchCertificateJobStatus, error) {
	return rmsGetConfigureSwitchCertificateJobStatus(ctx, b.client, jobID)
}

// BatchDisableSwitchMtls is NvSwitchManager::batch_disable_switch_mtls
// (rms.rs:4855).
func (b *RmsBackend) BatchDisableSwitchMtls(ctx context.Context, endpoints []SwitchEndpoint, services []int32) (string, error) {
	if len(endpoints) == 0 {
		return "", NewError(ErrRejectedBeforeDispatch, "switch mTLS disable requires at least one endpoint")
	}
	if len(services) == 0 {
		return "", NewError(ErrRejectedBeforeDispatch, "switch mTLS disable requires at least one service")
	}
	// Node resolution completes before RMS receives the mutation, so a
	// preparation failure is safe for the caller to retry.
	macs := make([]nettype.MAC, len(endpoints))
	for i, endpoint := range endpoints {
		macs[i] = endpoint.BmcMac
	}
	identities, cmErr := resolveSwitchIdentities(ctx, b.db, macs)
	if cmErr != nil {
		return "", NewError(ErrRejectedBeforeDispatch, "%s", cmErr.Error())
	}
	hostnames, cmErr := resolveSwitchMachineInterfaceHostnames(ctx, b.db, endpoints)
	if cmErr != nil {
		return "", NewError(ErrRejectedBeforeDispatch, "%s", cmErr.Error())
	}
	nodes := make([]rms.NodeInfo, 0, len(endpoints))
	for _, endpoint := range endpoints {
		resolved, err := b.resolveSwitchNode(identities, endpoint.BmcMac)
		if err != nil {
			return "", NewError(ErrRejectedBeforeDispatch, "%s", err)
		}
		nodes = append(nodes, buildSwitchNodeInfo(endpoint, resolved, hostnameFor(hostnames, endpoint.NvosMac)))
	}
	return rmsBatchDisableSwitchMtls(ctx, b.client, nodes, services)
}

// GetDisableSwitchMtlsJobStatus is
// NvSwitchManager::get_disable_switch_mtls_job_status (rms.rs:4907).
func (b *RmsBackend) GetDisableSwitchMtlsJobStatus(ctx context.Context, jobID string) (SwitchMtlsDisableJobStatus, error) {
	// rms_get_switch_mtls_disable_job_status (rms.rs:5679)
	jobs, cmErr := rmsGetSwitchJobTree(ctx, b.client, mtlsDisableJobLabels, jobID)
	if cmErr != nil {
		return SwitchMtlsDisableJobStatus{}, cmErr
	}
	// summarize_rms_switch_mtls_disable_jobs (rms.rs:5588)
	state, errText, cmErr := summarizeRmsSwitchJobTree(mtlsDisableJobLabels, jobID, jobs)
	if cmErr != nil {
		return SwitchMtlsDisableJobStatus{}, cmErr
	}
	return SwitchMtlsDisableJobStatus{State: SwitchMtlsDisableState(state), Error: errText}, nil
}

// ConfigureScaleUpFabricManager is
// NvSwitchManager::configure_scale_up_fabric_manager (rms.rs:4916).
func (b *RmsBackend) ConfigureScaleUpFabricManager(ctx context.Context, endpoints []SwitchEndpoint, topology string) (string, error) {
	nodes, cmErr := b.resolveScaleUpFabricNodes(ctx, endpoints)
	if cmErr != nil {
		return "", cmErr
	}
	response, err := b.client.ConfigureScaleUpFabricManagerV2(ctx, &rms.ConfigureScaleUpFabricManagerRequest{
		Nodes: &rms.NodeSet{Nodes: nodes},
		// RMS selects the V2 primary across the supplied fabric.
		Config: &rms.ScaleUpFabricConfig{TopologyType: topology},
	})
	if err != nil {
		return "", fromRmsError(err)
	}
	// scale_up_fabric_manager_job_id_from_rms (rms.rs:4004)
	if strings.TrimSpace(response.JobID) == "" {
		return "", NewError(ErrOperationOutcomeUnknown, "RMS ConfigureScaleUpFabricManagerV2 returned an empty job ID")
	}
	return response.JobID, nil
}

// GetScaleUpFabricManagerJobStatus is
// NvSwitchManager::get_scale_up_fabric_manager_job_status (rms.rs:4947).
func (b *RmsBackend) GetScaleUpFabricManagerJobStatus(ctx context.Context, jobID string) (*ScaleUpFabricManagerJobStatus, error) {
	response, err := b.client.GetJobStatus(ctx, &rms.GetJobStatusRequest{JobID: jobID, IncludeChildJobStates: false})
	if err != nil {
		if code, ok := rms.CodeOf(err); ok && code == codes.NotFound {
			return nil, nil
		}
		return nil, fromRmsError(err)
	}
	// scale_up_fabric_job_status_from_rms (rms.rs:3955)
	for _, job := range response.JobStates {
		if job.JobID != jobID {
			continue
		}
		switch job.ExecutionState {
		case rms.JobExecutionStateQueued, rms.JobExecutionStateRunning:
			return &ScaleUpFabricManagerJobStatus{Kind: FabricJobPending, Description: job.StateDescription}, nil
		case rms.JobExecutionStateCompleted:
			return &ScaleUpFabricManagerJobStatus{Kind: FabricJobCompleted}, nil
		case rms.JobExecutionStateFailed:
			status := &ScaleUpFabricManagerJobStatus{Kind: FabricJobFailed}
			if strings.TrimSpace(job.ErrorMessage) != "" {
				message := job.ErrorMessage
				status.Error = &message
			}
			return status, nil
		}
		return &ScaleUpFabricManagerJobStatus{Kind: FabricJobUnknown, ExecutionState: job.ExecutionState}, nil
	}
	return nil, nil
}

// scaleUpFabricResponseStatusFromRms is
// scale_up_fabric_response_status_from_rms (rms.rs:3947).
func scaleUpFabricResponseStatusFromRms(status int32) ScaleUpFabricResponseStatus {
	switch status {
	case rms.ReturnCodeSuccess:
		return ScaleUpFabricResponseStatus{Kind: FabricResponseSuccess}
	case rms.ReturnCodeFailure:
		return ScaleUpFabricResponseStatus{Kind: FabricResponseFailure}
	}
	return ScaleUpFabricResponseStatus{Kind: FabricResponseUnknown, Raw: status}
}

// GetScaleUpFabricStatus is NvSwitchManager::get_scale_up_fabric_status
// (rms.rs:4974).
func (b *RmsBackend) GetScaleUpFabricStatus(ctx context.Context, endpoints []SwitchEndpoint) (ScaleUpFabricStatus, error) {
	nodes, cmErr := b.resolveScaleUpFabricNodes(ctx, endpoints)
	if cmErr != nil {
		return ScaleUpFabricStatus{}, cmErr
	}
	response, err := b.client.GetScaleUpFabricStatus(ctx, &rms.GetScaleUpFabricStatusRequest{Nodes: &rms.NodeSet{Nodes: nodes}})
	if err != nil {
		return ScaleUpFabricStatus{}, fromRmsError(err)
	}
	// scale_up_fabric_status_from_rms (rms.rs:3984)
	out := ScaleUpFabricStatus{Status: scaleUpFabricResponseStatusFromRms(response.Status), ErrorMessage: response.ErrorMessage}
	if response.FabricStatus != nil {
		switches := make([]ScaleUpFabricSwitchStatus, 0, len(response.FabricStatus.Switches))
		for _, sw := range response.FabricStatus.Switches {
			switches = append(switches, ScaleUpFabricSwitchStatus{NodeID: sw.NodeID, Enabled: sw.Enabled, ErrorMessage: sw.ErrorMessage})
		}
		out.Switches = &switches
	}
	return out, nil
}

// fabricManagerStatusFromRms is fabric_manager_status_from_rms
// (rms.rs:4024).
func fabricManagerStatusFromRms(nodeID string, entry rms.ScaleUpFabricServiceStatusEntry) FabricManagerStatus {
	// A per-switch RMS error is authoritative; its JSON may be absent or stale.
	if strings.TrimSpace(entry.ErrorMessage) != "" {
		message := entry.ErrorMessage
		return FabricManagerStatus{FabricManagerState: FabricManagerUnknown, ErrorMessage: &message}
	}
	if strings.TrimSpace(entry.StatusJSON) == "" {
		return FabricManagerStatus{FabricManagerState: FabricManagerUnknown}
	}
	// RmsFabricManagerStatusPayload (rms.rs:4017)
	var payload struct {
		Status       *string `json:"status"`
		AdditionInfo *string `json:"addition-info"`
		Reason       *string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(entry.StatusJSON), &payload); err != nil {
		slog.Warn("Failed to parse RMS fabric-manager status JSON", "switch_id", nodeID, "error", err, "status_json", entry.StatusJSON)
		return FabricManagerStatus{FabricManagerState: FabricManagerUnknown}
	}
	state := FabricManagerUnknown
	if payload.Status != nil {
		switch *payload.Status {
		case "ok":
			state = FabricManagerOk
		case "not ok":
			state = FabricManagerNotOk
		}
	}
	return FabricManagerStatus{FabricManagerState: state, AdditionInfo: payload.AdditionInfo, Reason: payload.Reason}
}

// BatchGetScaleUpFabricServiceStatus is
// NvSwitchManager::batch_get_scale_up_fabric_service_status (rms.rs:4996).
func (b *RmsBackend) BatchGetScaleUpFabricServiceStatus(ctx context.Context, endpoints []SwitchEndpoint) (ScaleUpFabricServiceStatuses, error) {
	nodes, cmErr := b.resolveScaleUpFabricNodes(ctx, endpoints)
	if cmErr != nil {
		return ScaleUpFabricServiceStatuses{}, cmErr
	}
	response, err := b.client.BatchGetScaleUpFabricServiceStatus(ctx, &rms.BatchGetScaleUpFabricServiceStatusRequest{Nodes: &rms.NodeSet{Nodes: nodes}})
	if err != nil {
		return ScaleUpFabricServiceStatuses{}, fromRmsError(err)
	}
	// scale_up_fabric_service_statuses_from_rms (rms.rs:4086)
	out := ScaleUpFabricServiceStatuses{
		Status:          scaleUpFabricResponseStatusFromRms(response.Status),
		ServiceStatuses: make(map[string]FabricManagerStatus, len(response.ServiceStatuses)),
	}
	for nodeID, entry := range response.ServiceStatuses {
		out.ServiceStatuses[nodeID] = fabricManagerStatusFromRms(nodeID, entry)
	}
	return out, nil
}

// EnsureSwitchPasswordRotation is NvSwitchManager::ensure_password_rotation
// (rms.rs:5018).
func (b *RmsBackend) EnsureSwitchPasswordRotation(ctx context.Context, endpoint SwitchEndpoint, nextPassword string) (string, error) {
	macs := []nettype.MAC{endpoint.BmcMac}
	identities, cmErr := resolveSwitchIdentities(ctx, b.db, macs)
	if cmErr != nil {
		return "", cmErr
	}
	// Initial password rotation precedes managed switch creation. A managed
	// row with missing rack metadata must not fall back to expected inventory.
	if _, ok := identities[endpoint.BmcMac]; !ok {
		rows, err := namedRows(ctx, b.db, "switch::find_ids_by_bmc_macs", findSwitchIdsByBmcMacs, hwList(macs))
		if err != nil {
			return "", NewError(ErrInternal, "failed to look up switch for password rotation: %s", err)
		}
		if len(rows) == 0 {
			expected, cmErr := resolvePreIngestionSwitchIdentities(ctx, b.db, macs)
			if cmErr != nil {
				return "", cmErr
			}
			for mac, identity := range expected {
				identities[mac] = identity
			}
		}
	}

	resolved, err := b.resolveSwitchNode(identities, endpoint.BmcMac)
	if err != nil {
		return "", NewError(ErrInternal, "%s", err)
	}
	hostnames, cmErr := resolveSwitchMachineInterfaceHostnames(ctx, b.db, []SwitchEndpoint{endpoint})
	if cmErr != nil {
		return "", cmErr
	}
	device := buildSwitchPasswordRotationNodeInfo(endpoint, resolved, hostnameFor(hostnames, endpoint.NvosMac))
	return rmsEnsureSwitchPasswordRotation(ctx, b.client, device, endpoint.NvosCredentials, nextPassword)
}

// GetSwitchPasswordRotationJobStatus is
// NvSwitchManager::get_password_rotation_job_status (rms.rs:5069).
func (b *RmsBackend) GetSwitchPasswordRotationJobStatus(ctx context.Context, jobID string) (SwitchPasswordRotationState, error) {
	return rmsGetSwitchPasswordRotationJobStatus(ctx, b.client, jobID)
}
