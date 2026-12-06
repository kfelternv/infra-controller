package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// The scout half of crates/api-core/src/handlers/primary_interface.rs:
// update_primary_interface_from_scout (:327) and everything under it, the
// PCI comparison of crates/api-core/src/handlers/machine_discovery/scout_pci.rs
// and PciBdfOrderingKey (crates/api-model/src/pci.rs:55). The admin-facing
// update_primary_interface RPC path (:144, :176) is not ported; the inner
// function both share, apply_primary_interface_update (:496), is.

// --- interfaces ------------------------------------------------------------------

// primifInterface is the part of MachineInterfaceSnapshot this path reads.
type primifInterface struct {
	ID               string
	MAC              machinemodel.MAC
	Primary          bool
	AttachedDpuID    *string
	MachineID        *string
	BootInterfaceID  *string
	AdminSegmentType bool // network_segment_type == Some(NetworkSegmentType::Admin)
}

// primifMachineInterfaces is machine.status.interfaces.
func primifMachineInterfaces(machine *machinemodel.Machine) []primifInterface {
	out := make([]primifInterface, 0, len(machine.Row.Interfaces))
	for _, i := range machine.Row.Interfaces {
		p := primifInterface{
			ID:               i.ID.String(),
			MAC:              i.MacAddress,
			Primary:          i.PrimaryInterface,
			BootInterfaceID:  i.BootInterfaceID,
			AdminSegmentType: i.NetworkSegmentType != nil && *i.NetworkSegmentType == machinemodel.NetworkSegmentTypeAdmin,
		}
		if i.AttachedDpuMachineID != nil {
			p.AttachedDpuID = ptrTo(i.AttachedDpuMachineID.String())
		}
		if i.MachineID != nil {
			p.MachineID = ptrTo(i.MachineID.String())
		}
		out = append(out, p)
	}
	return out
}

// primifFindByMachineIDForUpdate is
// machine_interface::find_by_machine_id_for_update (:850): it locks the
// machine's non-BMC interface rows in id order and returns their snapshots,
// sorted by id.
func primifFindByMachineIDForUpdate(ctx context.Context, tx *sql.Tx, machineID string) ([]primifInterface, error) {
	const query = `
        SELECT id
        FROM machine_interfaces
        WHERE machine_id = $1
          AND interface_type != 'Bmc'
        ORDER BY id
        FOR UPDATE
    `
	rows, err := tx.QueryContext(ctx, query, machineID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// find_by(ObjectColumnFilter::List(IdColumn, ids)). sqlx binds a uuid[];
	// database/sql sends no bind type, hence the ::uuid[] cast.
	snapshots, err := scanInterfaces(tx.QueryContext(ctx, interfaceSnapshotSQL+" WHERE mi.id=ANY($1::uuid[])", ids))
	if err != nil {
		return nil, err
	}
	out := make([]primifInterface, 0, len(snapshots))
	for _, i := range snapshots {
		out = append(out, primifInterface{
			ID:               i.ID,
			MAC:              machinemodel.MAC(i.MAC),
			Primary:          i.Primary,
			AttachedDpuID:    i.AttachedDpuID,
			MachineID:        i.MachineID,
			BootInterfaceID:  i.BootInterfaceID,
			AdminSegmentType: i.SegType == "admin",
		})
	}
	// Lowercase hyphenated uuids order as the uuid bytes Rust sorts by.
	sort.SliceStable(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// primifLockAllAdminSegments is machine_interface::lock_all_admin_segments
// (:2677): advisory-lock every admin segment exclusively, in ascending id
// order.
func primifLockAllAdminSegments(ctx context.Context, tx *sql.Tx) error {
	// network_segment::list_segment_ids (network_segment.rs:427)
	rows, err := tx.QueryContext(ctx, "SELECT id FROM network_segments where network_segment_type=$1", "admin")
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return lockSegments(ctx, tx, ids, false)
}

// --- PCI BDF ordering key (crates/api-model/src/pci.rs) --------------------------

// primifParseBdfComponent is parse_bdf_component (:223).
func primifParseBdfComponent(component string, maximum uint32) (uint32, bool) {
	if component == "" {
		return 0, false
	}
	for i := 0; i < len(component); i++ {
		c := component[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return 0, false
		}
	}
	value, err := strconv.ParseUint(component, 16, 32)
	if err != nil || uint32(value) > maximum {
		return 0, false
	}
	return uint32(value), true
}

// primifBdfOrderingKey is PciBdfOrderingKey::from_bdf (:142): a PCI BDF in
// `domain:bus:device.function` form as its numeric components with trailing
// zeros removed (NumericPciOrderingKey::new), compared lexicographically.
func primifBdfOrderingKey(bdf string) ([]uint32, bool) {
	bdf = strings.TrimSpace(bdf)
	colon := strings.Split(bdf, ":")
	if len(colon) != 3 {
		return nil, false
	}
	endpoint := strings.Split(colon[2], ".")
	if len(endpoint) != 2 {
		return nil, false
	}
	parts := [4]string{colon[0], colon[1], endpoint[0], endpoint[1]}
	maxima := [4]uint32{0xffff, 0xff, 0x1f, 0x7}
	components := make([]uint32, 0, 4)
	for i, part := range parts {
		value, ok := primifParseBdfComponent(part, maxima[i])
		if !ok {
			return nil, false
		}
		components = append(components, value)
	}
	for len(components) > 1 && components[len(components)-1] == 0 {
		components = components[:len(components)-1]
	}
	return components, true
}

// --- scout PCI comparison (machine_discovery/scout_pci.rs) -----------------------

// ScoutPciComparison (:32), as its metric label renders.
const (
	primifMatchesStored       = "matches_stored"
	primifDiffersFromStored   = "differs_from_stored"
	primifMissingData         = "missing_data"
	primifIdentifierCollision = "identifier_collision"
)

// primifEligible is EligibleInterface (:45).
type primifEligible struct {
	interfaceID string
	mac         machinemodel.MAC
	dpuID       string
}

// primifSubject is ComparisonSubject (:72).
type primifSubject struct {
	interfaceID string
	mac         machinemodel.MAC
	pciSlot     *string
}

// primifComparison is Comparison (:91).
type primifComparison struct {
	comparison      string
	subject         *primifSubject
	desiredMAC      *machinemodel.MAC
	selectionSource *machinemodel.BootInterfaceSelectionSource
	reason          string
}

// primifDesiredMAC is machine.config.desired_boot_interface's MAC.
func primifDesiredMAC(machine *machinemodel.Machine) *machinemodel.MAC {
	if machine.DesiredBootInterface == nil {
		return nil
	}
	mac := machinemodel.BootInterfaceTargetMacAddress(machine.DesiredBootInterface.Value)
	return &mac
}

// primifComparisonFromMachine is Comparison::from_machine (:101).
func primifComparisonFromMachine(machine *machinemodel.Machine, comparison string, subject *primifSubject, reason string) *primifComparison {
	c := &primifComparison{comparison: comparison, subject: subject, desiredMAC: primifDesiredMAC(machine), reason: reason}
	if machine.BootInterfaceSelection != nil {
		c.selectionSource = &machine.BootInterfaceSelection.Source
	}
	return c
}

// candidateInterfaceID is Comparison::candidate_interface_id (:124).
func (c *primifComparison) candidateInterfaceID() (string, bool) {
	if c.subject == nil {
		return "", false
	}
	if c.comparison != primifMatchesStored && c.comparison != primifDiffersFromStored {
		return "", false
	}
	return c.subject.interfaceID, true
}

// emit is Comparison::emit (:134): the `scout_pci_evaluated` structured log,
// debug for a match and warning otherwise. Core also counts it in
// `carbide_scout_pci_evaluations_total`; nico-go has no metrics registry.
func (c *primifComparison) emit(ctx context.Context, machineID machinemodel.MachineID) {
	attrs := []any{
		"event_name", "scout_pci_evaluated",
		"metric_name", "carbide_scout_pci_evaluations_total",
		"result", c.comparison,
		"machine_id", machineID.String(),
		"reason", c.reason,
	}
	if c.subject != nil {
		attrs = append(attrs, "interface_mac_address", c.subject.mac.String())
		if c.subject.pciSlot != nil {
			attrs = append(attrs, "pci_slot", *c.subject.pciSlot)
		}
	}
	if c.desiredMAC != nil {
		attrs = append(attrs, "desired_mac_address", c.desiredMAC.String())
	}
	if c.selectionSource != nil {
		attrs = append(attrs, "selection_source", string(*c.selectionSource))
	}
	level := slog.LevelWarn
	if c.comparison == primifMatchesStored {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "Recorded scout PCI evaluation of the stored boot interface selection", attrs...)
}

// primifReported is the part of model::hardware_info::NetworkInterface the
// comparison reads.
type primifReported struct {
	mac  machinemodel.MAC
	slot *string // pci_properties.slot
}

// primifReportedInterfaces decodes hardware_info.network_interfaces. Core
// holds them decoded already (the MAC through carbide_network::deserialize_mlx_mac).
func primifReportedInterfaces(hardwareInfo *explorermodel.HardwareInfo) ([]primifReported, error) {
	if hardwareInfo == nil {
		return nil, nil
	}
	out := make([]primifReported, 0, len(hardwareInfo.NetworkInterfaces))
	for index, raw := range hardwareInfo.NetworkInterfaces {
		var element struct {
			MacAddress    string `json:"mac_address"`
			PciProperties *struct {
				Slot *string `json:"slot"`
			} `json:"pci_properties"`
		}
		if err := json.Unmarshal(raw, &element); err != nil {
			return nil, fmt.Errorf("hardware info network_interfaces[%d]: %w", index, err)
		}
		mac, err := explorermodel.ParseInputMAC(element.MacAddress)
		if err != nil {
			return nil, fmt.Errorf("hardware info network_interfaces[%d]: failed to parse input mac_address(%s): %w", index, element.MacAddress, err)
		}
		reported := primifReported{mac: machinemodel.MAC(mac)}
		if element.PciProperties != nil {
			reported.slot = element.PciProperties.Slot
		}
		out = append(out, reported)
	}
	return out, nil
}

// primifEligibleInterfaces is eligible_interfaces (:278): this host's Admin
// interfaces that are attached to DPU machines, sorted by interface id.
func primifEligibleInterfaces(machine *machinemodel.Machine, interfaces []primifInterface) []primifEligible {
	var out []primifEligible
	for _, i := range interfaces {
		if i.AttachedDpuID == nil {
			continue
		}
		if i.MachineID != nil && *i.MachineID == machine.ID.String() && i.AdminSegmentType {
			out = append(out, primifEligible{interfaceID: i.ID, mac: i.MAC, dpuID: *i.AttachedDpuID})
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].interfaceID < out[b].interfaceID })
	return out
}

func primifSubjectForInterface(i primifEligible) *primifSubject {
	return &primifSubject{interfaceID: i.interfaceID, mac: i.mac}
}

// primifCandidate is Candidate (:53).
type primifCandidate struct {
	iface       primifEligible
	orderingKey []uint32
	pciSlot     string
}

func (c primifCandidate) subject() *primifSubject {
	slot := c.pciSlot
	return &primifSubject{interfaceID: c.iface.interfaceID, mac: c.iface.mac, pciSlot: &slot}
}

// primifCandidatesFromReport is candidates_from_report (:317): every eligible
// MAC matched to one report row and one complete endpoint BDF. A non-nil
// comparison is the Err arm.
func primifCandidatesFromReport(reported []primifReported, machine *machinemodel.Machine, eligible []primifEligible) ([]primifCandidate, *primifComparison) {
	candidates := make([]primifCandidate, 0, len(eligible))
	for _, iface := range eligible {
		var matches []primifReported
		for _, r := range reported {
			if r.mac == iface.mac {
				matches = append(matches, r)
			}
		}
		if len(matches) == 0 {
			return nil, primifComparisonFromMachine(machine, primifMissingData, primifSubjectForInterface(iface),
				"eligible interface has no scout report row")
		}
		if len(matches) > 1 {
			return nil, primifComparisonFromMachine(machine, primifIdentifierCollision, primifSubjectForInterface(iface),
				"eligible interface has multiple scout report rows")
		}

		pciSlot := ""
		if matches[0].slot != nil {
			pciSlot = strings.TrimSpace(*matches[0].slot)
		}
		if pciSlot == "" {
			return nil, primifComparisonFromMachine(machine, primifMissingData, primifSubjectForInterface(iface),
				"eligible interface report has no PCI BDF")
		}
		orderingKey, ok := primifBdfOrderingKey(pciSlot)
		if !ok {
			slot := pciSlot
			return nil, primifComparisonFromMachine(machine, primifMissingData,
				&primifSubject{interfaceID: iface.interfaceID, mac: iface.mac, pciSlot: &slot},
				"eligible interface report has malformed PCI BDF")
		}
		candidates = append(candidates, primifCandidate{iface: iface, orderingKey: orderingKey, pciSlot: pciSlot})
	}

	for i, candidate := range candidates {
		for _, earlier := range candidates[:i] {
			if slices.Equal(earlier.orderingKey, candidate.orderingKey) {
				return nil, primifComparisonFromMachine(machine, primifIdentifierCollision, candidate.subject(),
					"eligible interfaces share a parsed PCI BDF key")
			}
		}
	}
	return candidates, nil
}

// primifCompare is scout_pci::compare (:202): it compares the endpoint PCI
// BDFs scout reported with the stored boot interface. nil is None.
func primifCompare(reported []primifReported, machine *machinemodel.Machine) *primifComparison {
	interfaces := primifMachineInterfaces(machine)
	eligible := primifEligibleInterfaces(machine, interfaces)
	if len(eligible) < 2 {
		return nil
	}

	desiredMAC := primifDesiredMAC(machine)
	desiredIsEligible := false
	if desiredMAC != nil {
		for _, i := range eligible {
			if i.mac == *desiredMAC {
				desiredIsEligible = true
				break
			}
		}
		if !desiredIsEligible {
			for _, i := range interfaces {
				if i.MachineID != nil && *i.MachineID == machine.ID.String() && i.MAC == *desiredMAC {
					return nil
				}
			}
		}
	}

	// first_duplicate_mac (:299), first_duplicate_dpu (:308)
	for i, iface := range eligible {
		for _, earlier := range eligible[:i] {
			if earlier.mac == iface.mac {
				return primifComparisonFromMachine(machine, primifIdentifierCollision, primifSubjectForInterface(iface),
					"eligible interface MAC is not unique")
			}
		}
	}
	for i, iface := range eligible {
		for _, earlier := range eligible[:i] {
			if earlier.dpuID == iface.dpuID {
				return primifComparisonFromMachine(machine, primifIdentifierCollision, primifSubjectForInterface(iface),
					"eligible interface DPU ID is not unique")
			}
		}
	}

	candidates, failed := primifCandidatesFromReport(reported, machine, eligible)
	if failed != nil {
		return failed
	}
	// min_by keeps the first of equal minima; the keys are unique here.
	candidate := candidates[0]
	for _, other := range candidates[1:] {
		if slices.Compare(other.orderingKey, candidate.orderingKey) < 0 {
			candidate = other
		}
	}

	if desiredMAC == nil {
		return primifComparisonFromMachine(machine, primifMissingData, candidate.subject(), "stored boot interface is missing")
	}
	if !desiredIsEligible {
		return primifComparisonFromMachine(machine, primifMissingData, candidate.subject(),
			"stored boot interface is not present on this host")
	}

	// compare_candidate (:401)
	if candidate.iface.mac == *desiredMAC {
		return primifComparisonFromMachine(machine, primifMatchesStored, candidate.subject(),
			"candidate matches the stored boot interface")
	}
	return primifComparisonFromMachine(machine, primifDiffersFromStored, candidate.subject(),
		"candidate differs from the stored boot interface")
}

// --- primary_interface.rs helpers ------------------------------------------------

// primifScoutMayReplaceSource is scout_may_replace_source (:65): scout may
// replace only a selection recorded as RedfishChassisId or
// RedfishSerialNumber.
func primifScoutMayReplaceSource(source machinemodel.BootInterfaceSelectionSource) bool {
	switch source {
	case machinemodel.BootInterfaceSelectionSourceRedfishChassisID,
		machinemodel.BootInterfaceSelectionSourceRedfishSerialNumber:
		return true
	}
	return false
}

func primifSourceIsReplaceable(machine *machinemodel.Machine) bool {
	return machine.BootInterfaceSelection != nil && primifScoutMayReplaceSource(machine.BootInterfaceSelection.Source)
}

// primifScoutStateIsEligible is scout_state_is_eligible (:78): Ready, or
// HostInit with machine state Discovered.
func primifScoutStateIsEligible(state machinemodel.ManagedHostState) bool {
	switch s := state.(type) {
	case machinemodel.ManagedHostStateReady:
		return true
	case machinemodel.ManagedHostStateHostInit:
		_, discovered := s.MachineState.(machinemodel.MachineStateDiscovered)
		return discovered
	}
	return false
}

// primifScoutMayReplaceCurrentPrimary is scout_may_replace_current_primary
// (:93): no primary, or exactly one primary that is attached to a DPU.
func primifScoutMayReplaceCurrentPrimary(interfaces []primifInterface) bool {
	var first *primifInterface
	count := 0
	for i := range interfaces {
		if !interfaces[i].Primary {
			continue
		}
		if first == nil {
			first = &interfaces[i]
		}
		count++
	}
	if first == nil {
		return true
	}
	return first.AttachedDpuID != nil && count == 1
}

// primifBootTargetForInterface is boot_target_for_interface (:106): a Pair
// when the interface id is present and not blank, the MAC alone otherwise.
func primifBootTargetForInterface(mac machinemodel.MAC, interfaceID *string) machinemodel.MachineBootInterfaceTarget {
	if interfaceID != nil {
		if canonical, ok := machinemodel.CanonicalRedfishBootInterfaceID(*interfaceID); ok {
			return machinemodel.MachineBootInterfaceTargetPair{
				Interface: machinemodel.MachineBootInterface{MacAddress: mac, InterfaceID: canonical},
			}
		}
	}
	return machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: mac}
}

// primifScoutBootTargetForInterface is scout_boot_target_for_interface
// (:127): a candidate whose MAC is the desired MAC is requested as MacOnly,
// so that set keeps any stored Pair.
func primifScoutBootTargetForInterface(iface *primifInterface, desiredMAC *machinemodel.MAC) machinemodel.MachineBootInterfaceTarget {
	if desiredMAC != nil && *desiredMAC == iface.MAC {
		return machinemodel.MachineBootInterfaceTargetMacOnly{MacAddress: iface.MAC}
	}
	return primifBootTargetForInterface(iface.MAC, iface.BootInterfaceID)
}

// primifStatus maps the errors of this path to the status Core's
// CarbideError gives them.
func primifStatus(err error) error {
	var invalid *machinedb.DesiredBootInterfaceInvalidArgumentError
	if errors.As(err, &invalid) {
		return invalidArg("%s", invalid.Message)
	}
	return machineStatus(err)
}

// primifCorrectionEnabled is
// `api.runtime_config.scout_boot_interface_correction_enabled` (default
// false). DiscoveryConfig belongs to machine_discovery_config.go and has no
// such field yet; this reads the bool field named
// ScoutBootInterfaceCorrectionEnabled once it is there and is false until
// then.
func primifCorrectionEnabled(cfg Config) bool {
	field := reflect.ValueOf(cfg.Discovery).FieldByName("ScoutBootInterfaceCorrectionEnabled")
	return field.IsValid() && field.Kind() == reflect.Bool && field.Bool()
}

// --- update_primary_interface_from_scout -----------------------------------------

// updatePrimaryInterfaceFromScout is handlers::primary_interface::update_primary_interface_from_scout (:327).
// reconciliationNeeded is PrimaryInterfaceUpdate.reconciliation_needed. The error is a gRPC status as Core's
// CarbideError would map; the caller only logs it.
func (s *Server) updatePrimaryInterfaceFromScout(ctx context.Context, hostMachineID machinemodel.HostMachineID, hardwareInfo *explorermodel.HardwareInfo) (reconciliationNeeded bool, err error) {
	return s.primifUpdateFromScout(ctx, primifCorrectionEnabled(s.cfg), hostMachineID, hardwareInfo)
}

// primifUpdateFromScout is update_primary_interface_from_scout with
// scout_boot_interface_correction_enabled passed in.
func (s *Server) primifUpdateFromScout(ctx context.Context, correctionEnabled bool, hostMachineID machinemodel.HostMachineID, hardwareInfo *explorermodel.HardwareInfo) (bool, error) {
	// First, load the machine and compare its stored boot interface with this scout report.
	machine, err := machinedb.FindOne(ctx, s.db, hostMachineID.MachineID, machinedb.MachineSearchConfig{})
	if err != nil {
		return false, primifStatus(err)
	}
	if machine == nil {
		return false, notFound("Machine", hostMachineID.String())
	}
	reported, err := primifReportedInterfaces(hardwareInfo)
	if err != nil {
		return false, internalf("%s", err)
	}
	comparison := primifCompare(reported, machine)
	if comparison == nil {
		return false, nil
	}
	_, hasCandidate := comparison.candidateInterfaceID()
	comparison.emit(ctx, hostMachineID.MachineID)

	// Then, stop before taking update locks unless this report can drive enabled reconciliation.
	if !correctionEnabled ||
		!hasCandidate ||
		!primifSourceIsReplaceable(machine) ||
		!primifScoutStateIsEligible(machine.State.Value) ||
		!primifScoutMayReplaceCurrentPrimary(primifMachineInterfaces(machine)) {
		return false, nil
	}

	// Now, take the shared update locks and repeat the comparison and safety checks against the
	// locked records before changing anything.
	release, err := s.admitAdminLock(ctx)
	if err != nil {
		return false, err
	}
	defer release()

	reconciliationNeeded := false
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		if err := primifLockAllAdminSegments(ctx, tx); err != nil {
			return coreStatus(err)
		}
		interfaceSnapshots, err := primifFindByMachineIDForUpdate(ctx, tx, hostMachineID.String())
		if err != nil {
			return coreStatus(err)
		}
		// This locks the Machine row with `FOR UPDATE`; the snapshot below is read after that wait.
		if _, err := machinedb.LockDesiredBootInterface(ctx, tx, hostMachineID); err != nil {
			return primifStatus(err)
		}
		machine, err := machinedb.FindOne(ctx, tx, hostMachineID.MachineID, machinedb.MachineSearchConfig{})
		if err != nil {
			return primifStatus(err)
		}
		if machine == nil {
			return internalf("machine %s disappeared while its database record was locked", hostMachineID)
		}
		newPrimaryInterface, bootTarget, err := primifSelectFromScout(ctx, tx, hostMachineID, reported, machine, interfaceSnapshots)
		if err != nil {
			return err
		}
		if newPrimaryInterface == nil {
			return nil // txn.commit()
		}
		primaryChanged := !newPrimaryInterface.Primary
		// Changing only the primary flag still needs a desired generation so machine-controller runs.
		// Reuse any pending generation instead of creating another one.
		_, pending := machine.PendingBootInterfaceConfigVersion()
		forceReconcile := primaryChanged && !pending
		desiredChanged, err := s.primifApplyUpdate(ctx, tx, hostMachineID, interfaceSnapshots, newPrimaryInterface, bootTarget,
			machinemodel.BootInterfaceSelectionSourceScoutReportPci, forceReconcile)
		if err != nil {
			return err
		}
		reconciliationNeeded = primaryChanged || desiredChanged
		return nil
	})
	if err != nil {
		return false, err
	}
	return reconciliationNeeded, nil
}

// primifSelectFromScout is select_primary_interface_from_scout (:423): it
// rechecks the scout PCI selection against the locked machine and interface
// records. A nil interface is None.
func primifSelectFromScout(ctx context.Context, tx *sql.Tx, hostMachineID machinemodel.HostMachineID, reported []primifReported,
	machine *machinemodel.Machine, interfaceSnapshots []primifInterface) (*primifInterface, machinemodel.MachineBootInterfaceTarget, error) {
	// First, confirm that scout can still replace the selection source now that the machine row is
	// locked.
	if !primifSourceIsReplaceable(machine) {
		return nil, nil, nil
	}

	// Then, repeat the PCI comparison against the locked machine.
	comparison := primifCompare(reported, machine)
	if comparison == nil {
		return nil, nil, nil
	}
	interfaceID, hasCandidate := comparison.candidateInterfaceID()

	// Now, make sure the locked machine state and primary records still allow an automatic update.
	if !primifScoutStateIsEligible(machine.State.Value) || !primifScoutMayReplaceCurrentPrimary(interfaceSnapshots) {
		return nil, nil, nil
	}
	if !hasCandidate {
		return nil, nil, nil
	}

	var candidate *primifInterface
	for i := range interfaceSnapshots {
		if interfaceSnapshots[i].ID == interfaceID {
			candidate = &interfaceSnapshots[i]
			break
		}
	}
	if candidate == nil {
		return nil, nil, internalf("scout selected interface %s on host %s, but the locked interface does not exist", interfaceID, hostMachineID)
	}

	// Finally, do not compete with a primary interface that Site Explorer has already planned.
	// predicted_machine_interface::find_by_machine_id (:136), reading only primary_interface.
	hasPrimaryPrediction, err := primifHasPrimaryPrediction(ctx, tx, hostMachineID.String())
	if err != nil {
		return nil, nil, coreStatus(err)
	}
	if hasPrimaryPrediction {
		return nil, nil, nil
	}

	// Allocation also locks the Machine row, so it cannot commit concurrently. Read the Instance
	// ID without locking it to avoid reversing the lock order used by release.
	// instance::find_id_by_machine_id (instance.rs:558)
	var instanceID string
	switch err := tx.QueryRowContext(ctx, "SELECT id from instances WHERE machine_id = $1", hostMachineID.String()).Scan(&instanceID); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, nil, coreStatus(err)
	default:
		return nil, nil, nil
	}

	return candidate, primifScoutBootTargetForInterface(candidate, primifDesiredMAC(machine)), nil
}

// primifHasPrimaryPrediction is the `any(prediction.primary_interface)` over
// predicted_machine_interface::find_by_machine_id (:136).
func primifHasPrimaryPrediction(ctx context.Context, q querier, machineID string) (bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, machine_id, mac_address, expected_network_segment_type, boot_interface_id, primary_interface FROM predicted_machine_interfaces WHERE machine_id=$1", machineID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var (
			id, owner, macText, segmentType string
			boot                            sql.NullString
			primary                         bool
		)
		if err := rows.Scan(&id, &owner, &macText, &segmentType, &boot, &primary); err != nil {
			return false, err
		}
		if primary {
			found = true
		}
	}
	return found, rows.Err()
}

// primifApplyUpdate is apply_primary_interface_update (:496): it updates the
// primary flag and the desired boot selection in the caller's locked
// transaction and returns SetDesiredBootInterfaceOutcome.desired_changed.
func (s *Server) primifApplyUpdate(ctx context.Context, tx *sql.Tx, hostMachineID machinemodel.HostMachineID,
	interfaceSnapshots []primifInterface, newPrimaryInterface *primifInterface, bootTarget machinemodel.MachineBootInterfaceTarget,
	source machinemodel.BootInterfaceSelectionSource, forceReconcile bool) (bool, error) {
	var currentPrimary *primifInterface
	for i := range interfaceSnapshots {
		if interfaceSnapshots[i].Primary {
			currentPrimary = &interfaceSnapshots[i]
			break
		}
	}
	currentPrimaryIsAdmin := currentPrimary != nil && currentPrimary.AdminSegmentType

	if !newPrimaryInterface.Primary {
		previous := "None"
		if currentPrimary != nil {
			previous = currentPrimary.ID
		}
		slog.Info("Moving host primary interface", "machine_id", hostMachineID.String(),
			"new_primary_interface_id", newPrimaryInterface.ID, "previous_primary_interface_id", previous)

		// Preserve the active admin address before moving the primary flag. A host with no current
		// admin primary skips this pass; reconciliation assigns the address after the primary
		// flag changes.
		if currentPrimaryIsAdmin {
			if _, err := s.adminrecReconcileForHost(ctx, tx, hostMachineID.String()); err != nil {
				return false, coreStatus(err)
			}
		}

		if currentPrimary != nil {
			if err := setPrimaryInterface(ctx, tx, currentPrimary.ID, false); err != nil {
				return false, coreStatus(err)
			}
		}
		if err := setPrimaryInterface(ctx, tx, newPrimaryInterface.ID, true); err != nil {
			return false, coreStatus(err)
		}
		if _, err := s.adminrecReconcileForHost(ctx, tx, hostMachineID.String()); err != nil {
			return false, coreStatus(err)
		}

		networkConfig, err := machinedb.GetNetworkConfig(ctx, tx, hostMachineID.MachineID)
		if err != nil {
			return false, primifStatus(err)
		}
		// The Machine row was locked before this version was read, so another transaction cannot
		// change the version before this update. The update must therefore match one row.
		applied, err := machinedb.PrimaryInterfaceTryUpdateNetworkConfig(ctx, tx, hostMachineID.MachineID, networkConfig.Version, networkConfig.Value)
		if err != nil {
			return false, primifStatus(err)
		}
		if !applied {
			return false, internalf("network configuration update for machine %s returned no row at version %s while the machine record was locked",
				hostMachineID, networkConfig.Version)
		}
	}

	var (
		outcome machinedb.SetDesiredBootInterfaceOutcome
		err     error
	)
	if forceReconcile {
		outcome, err = machinedb.ForceSetDesiredBootInterface(ctx, tx, hostMachineID, bootTarget, source)
	} else {
		outcome, err = machinedb.SetDesiredBootInterface(ctx, tx, hostMachineID, bootTarget, source)
	}
	if err != nil {
		return false, primifStatus(err)
	}
	return outcome.DesiredChanged, nil
}
