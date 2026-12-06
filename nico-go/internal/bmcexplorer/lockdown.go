package bmcexplorer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// This file ports lockdown_status, machine_setup_status and their helpers
// from crates/bmc-explorer/src/lib.rs.

// biosStr is bios.attribute(key).str_value().
func biosStr(bios jmap, key string) *string {
	return jStrPtr(jObj(bios, "Attributes"), key)
}

// enumDebug is the Debug name of an nv-redfish generated enum: the listed
// members under their Rust names, anything else UnsupportedValue.
func enumDebug(value string, members map[string]string) string {
	if name, ok := members[value]; ok {
		return name
	}
	return "UnsupportedValue"
}

var (
	enabledDisabledNames = map[string]string{"Enabled": "Enabled", "Disabled": "Disabled"}
	fpModeNames          = map[string]string{"Server": "Server", "Shared": "Shared", "BMC": "Bmc"}
	portSwitchingNames   = map[string]string{"BMC": "Bmc", "Server": "Server"}
	smcPrivilegeNames    = map[string]string{
		"Administrator": "Administrator", "Operator": "Operator", "User": "User",
		"Callback": "Callback", "DisableKCS": "DisableKcs",
	}
)

// anyHostInterfaceEnabled: an interface that does not report
// InterfaceEnabled counts as enabled.
func anyHostInterfaceEnabled(interfaces []jmap) bool {
	return slices.ContainsFunc(interfaces, func(i jmap) bool {
		enabled, ok := jBool(i, "InterfaceEnabled")
		return !ok || enabled
	})
}

func lockdown(status explorermodel.InternalLockdownStatus, message string) *explorermodel.LockdownStatus {
	return &explorermodel.LockdownStatus{Status: status, Message: message}
}

func strEq(s *string, want string) bool { return s != nil && *s == want }

// lockdownStatus is lockdown_status.
func lockdownStatus(hw hwType, sys *exploredSystem, mgr *exploredManager, chassis *exploredChassisCollection) (*explorermodel.LockdownStatus, *crawlErr) {
	bios := sys.bios
	switch hw {
	case hwViking:
		if bios == nil {
			return nil, notProvided("bios")
		}
		kcs := biosStr(bios, "KcsInterfaceDisable")
		redfish := biosStr(bios, "RedfishEnable")
		var parts []string
		if kcs != nil {
			parts = append(parts, "ipmi_kcs_disable="+*kcs)
		}
		if redfish != nil {
			parts = append(parts, "redfish_enable="+*redfish)
		}
		status := explorermodel.LockdownPartial
		switch {
		case kcs == nil && redfish == nil:
			status = explorermodel.LockdownDisabled
		case strEq(kcs, "Deny All") && redfish != nil:
			status = explorermodel.LockdownEnabled
		case strEq(kcs, "Allow All") && strEq(redfish, "Enabled"):
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, strings.Join(parts, ", ")+"."), nil

	case hwAmi:
		if bios == nil {
			return nil, notProvided("bios")
		}
		if !mgr.hasHostInterfaces {
			return nil, notProvided("host interfaces")
		}
		hi := anyHostInterfaceEnabled(mgr.hostInterfaces)
		kcsacp := biosStr(bios, "KCSACP")
		usb000 := biosStr(bios, "USB000")
		message := fmt.Sprintf("kcsacp: %s; usb000: %s; host_interfaces: %t", rustDebugOptStr(kcsacp), rustDebugOptStr(usb000), hi)
		status := explorermodel.LockdownPartial
		switch {
		case strEq(kcsacp, "Deny All") && strEq(usb000, "Disabled") && !hi:
			status = explorermodel.LockdownEnabled
		case strEq(kcsacp, "Allow All") && strEq(usb000, "Enabled") && hi:
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil

	case hwLenovoGb300:
		// Grace-based AMI host BMC: neither the KCS BIOS attribute nor the
		// OEM ConfigBMC endpoint. Lockdown is the USB support attribute
		// together with the host interface state.
		if bios == nil {
			return nil, notProvided("bios")
		}
		usb000 := biosStr(bios, "USB000")
		if !mgr.hasHostInterfaces {
			return nil, notProvided("host interfaces")
		}
		hi := anyHostInterfaceEnabled(mgr.hostInterfaces)
		message := fmt.Sprintf("usb_support=%s; host_interface=%t", rustDebugOptStr(usb000), hi)
		status := explorermodel.LockdownPartial
		switch {
		case strEq(usb000, "USB000Disabled") && !hi:
			status = explorermodel.LockdownEnabled
		case strEq(usb000, "USB000Enabled") && hi:
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil

	case hwGigaComputingAmi:
		if !mgr.hasHostInterfaces {
			return nil, notProvided("host interfaces")
		}
		return gigaComputingAmiLockdownStatus(mgr.hostInterfaces), nil

	case hwDell:
		if mgr.dellAttributes == nil {
			return nil, notProvided("Dell OEM Attributes")
		}
		attrs := jObj(mgr.dellAttributes, "Attributes")
		systemLockdown, ok := jStr(attrs, "Lockdown.1.SystemLockdown")
		if !ok {
			return nil, notProvided("Dell OEM Attributes: SystemLockdown")
		}
		racadm, ok := jStr(attrs, "Racadm.1.Enable")
		if !ok {
			return nil, notProvided("Dell OEM Attributes: Racadm")
		}
		message := fmt.Sprintf("BMC: system_lockdown=%s, racadm=%s.", systemLockdown, racadm)
		status := explorermodel.LockdownPartial
		switch {
		case systemLockdown == "Enabled" && racadm == "Disabled":
			status = explorermodel.LockdownEnabled
		case systemLockdown == "Disabled" && racadm == "Enabled":
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil

	case hwLenovoAmi:
		if mgr.amiConfigBmc == nil {
			return nil, notProvided("AMI Manager ConfigBMC")
		}
		if !mgr.hasHostInterfaces {
			return nil, notProvided("host interfaces")
		}
		var iface *bool
		if len(mgr.hostInterfaces) > 0 {
			enabled, ok := jBool(mgr.hostInterfaces[0], "InterfaceEnabled")
			iface = ptr(!ok || enabled)
		}
		return lenovoAmiLockdownStatus(mgr.amiConfigBmc, iface), nil

	case hwLenovo:
		oem := jPath(mgr.manager, "Oem", "Lenovo")
		if oem == nil {
			return nil, notProvided("Lenovo manager OEM")
		}
		// KCSEnabled is a boolean in the 0.1 schema, an enum string in 1.0.
		var kcs string
		switch v := oem["KCSEnabled"].(type) {
		case bool:
			kcs = "Disabled"
			if v {
				kcs = "Enabled"
			}
		case string:
			kcs = v
		default:
			return nil, notProvided("Lenovo manager: KCS state")
		}
		if mgr.lenovoSecurity == nil {
			return nil, notProvided("Lenovo security service")
		}
		rollback, ok := jStr(jObj(mgr.lenovoSecurity, "Configurator"), "FWRollback")
		if !ok {
			return nil, notProvided("Lenovo security service: firmware rollback status")
		}
		var ethUSB *bool
		for _, iface := range mgr.ethInterfaces {
			if id, _ := jStr(iface, "Id"); id == "ToHost" {
				ethUSB = jBoolPtr(iface, "InterfaceEnabled")
				break
			}
		}
		if ethUSB == nil {
			return nil, notProvided("Lenovo manager ethernet interfaces: enabled property")
		}
		sysOem := jPath(sys.system, "Oem", "Lenovo")
		if sysOem == nil {
			return nil, notProvided("Lenovo computer system")
		}
		usb := jObj(sysOem, "USBManagementPortAssignment")
		if usb == nil {
			usb = jObj(sysOem, "FrontPanelUSB")
		}
		fpMode, ok := jStr(usb, "FPMode")
		if !ok {
			return nil, notProvided("Lenovo computer system: front panel mode")
		}
		portSwitchingTo, ok := jStr(usb, "PortSwitchingTo")
		if !ok {
			return nil, notProvided("Lenovo computer system: port switching to")
		}
		message := fmt.Sprintf("kcs=%t, firmware_rollback=%s, ethernet_over_usb=%t, front_panel_usb=%s/%s",
			kcs == "Enabled", enumDebug(rollback, enabledDisabledNames), *ethUSB,
			enumDebug(fpMode, fpModeNames), enumDebug(portSwitchingTo, portSwitchingNames))
		status := explorermodel.LockdownPartial
		switch {
		case kcs == "Disabled" && rollback == "Disabled" && !*ethUSB && fpMode == "Server":
			status = explorermodel.LockdownEnabled
		case kcs == "Enabled" && rollback == "Enabled" && *ethUSB && fpMode == "Shared" && portSwitchingTo == "Server":
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil

	case hwSupermicro:
		if !mgr.hasHostInterfaces {
			return nil, notProvided("host interfaces")
		}
		hi := anyHostInterfaceEnabled(mgr.hostInterfaces)
		privilege, hasPrivilege := jStr(mgr.supermicroKcs, "Privilege")
		sysLockdown, ok := jBool(mgr.supermicroLock, "SysLockdownEnabled")
		if !ok {
			return nil, notProvided("Supermicro lockdown status")
		}
		ipmiHost := jBoolPtr(jObj(sys.system, "IPMIHostInterface"), "ServiceEnabled")
		// {kcs_privilege:#?} is Rust's pretty Debug of Option<Privilege>.
		privilegeText := "None"
		if hasPrivilege {
			privilegeText = "Some(\n    " + enumDebug(privilege, smcPrivilegeNames) + ",\n)"
		}
		message := fmt.Sprintf("SysLockdownEnabled=%t, kcs_privilege=%s, host_interface_enabled=%t, ipmi_host_interface_enabled=%s",
			sysLockdown, privilegeText, hi, rustDebugOptBool(ipmiHost))

		model, _ := jStr(sys.system, "Model")
		// ARS-121L-DNR and ARS-221GL-FNB-NC24B must keep HostInterface
		// enabled to PXE boot.
		mustKeepHostInterface := strings.Contains(model, "ARS-121L-DNR") || strings.Contains(model, "ARS-221GL-FNB-NC24B")
		var inbandLocked, inbandUnlocked bool
		if chassis.isMgxC2() {
			inbandLocked = ipmiHost == nil || !*ipmiHost
			inbandUnlocked = ipmiHost == nil || *ipmiHost
		} else {
			inbandLocked = hasPrivilege && privilege == "Callback"
			inbandUnlocked = !hasPrivilege || privilege == "Administrator"
		}
		hostInterfaceLocked := mustKeepHostInterface || !hi
		status := explorermodel.LockdownPartial
		switch {
		case sysLockdown && inbandLocked && hostInterfaceLocked:
			status = explorermodel.LockdownEnabled
		case !sysLockdown && inbandUnlocked && hi:
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil

	case hwHpe:
		if bios == nil {
			return nil, notProvided("bios")
		}
		usbBoot := biosStr(bios, "UsbBoot")
		virtualNIC, ok := jBool(jPath(mgr.manager, "Oem", "Hpe"), "VirtualNICEnabled")
		if !ok {
			return nil, notProvided("HPE manager virtual NIC state")
		}
		usbText := "Unknown"
		if usbBoot != nil {
			usbText = *usbBoot
		}
		message := fmt.Sprintf("usb_boot=%s, virtual_nic_enabled=%t", usbText, virtualNIC)
		status := explorermodel.LockdownPartial
		switch {
		case strEq(usbBoot, "Disabled") && !virtualNIC:
			status = explorermodel.LockdownEnabled
		case strEq(usbBoot, "Enabled") && virtualNIC:
			status = explorermodel.LockdownDisabled
		}
		return lockdown(status, message), nil
	}
	return nil, nil
}

// lenovoAmiLockdownStatus is lenovo_ami_lockdown_status.
func lenovoAmiLockdownStatus(attrs jmap, iface *bool) *explorermodel.LockdownStatus {
	names := []string{"LockoutHostControl", "LockdownBiosSettingsChange", "LockdownBiosUpgradeDowngrade"}
	allEnabled := iface != nil && !*iface
	allDisabled := iface != nil && *iface
	var parts []string
	for _, name := range names {
		value, ok := jStr(attrs, name)
		enabled := ok && value == "Enable"
		allEnabled = allEnabled && ok && enabled
		allDisabled = allDisabled && ok && !enabled
		if ok {
			if enabled {
				parts = append(parts, name+"=Enable")
			} else {
				parts = append(parts, name+"=Disable")
			}
		}
	}
	status := explorermodel.LockdownPartial
	switch {
	case allEnabled:
		status = explorermodel.LockdownEnabled
	case allDisabled:
		status = explorermodel.LockdownDisabled
	}
	return lockdown(status, strings.Join(parts, ", ")+", host_interface="+rustDebugOptBool(iface))
}

// gigaComputingAmiLockdownStatus is giga_computing_ami_lockdown_status. KCS
// is not represented: it is neither configurable nor readable over Redfish
// on this platform.
func gigaComputingAmiLockdownStatus(hostInterfaces []jmap) *explorermodel.LockdownStatus {
	isLocked, isUnlocked := len(hostInterfaces) > 0, len(hostInterfaces) > 0
	var parts []string
	for _, hi := range hostInterfaces {
		iface := true
		if v, ok := jBool(hi, "InterfaceEnabled"); ok {
			iface = v
		}
		authNone := true
		if modes, ok := jArr(hi, "AuthenticationModes"); ok {
			authNone = slices.Contains(modes, any("AuthNone"))
		}
		bootstrap := true
		if v, ok := jBool(jObj(hi, "CredentialBootstrapping"), "Enabled"); ok {
			bootstrap = v
		}
		parts = append(parts, fmt.Sprintf("host_interface=%t, auth_none=%t, cred_bootstrap=%t", iface, authNone, bootstrap))
		isLocked = isLocked && !iface && !authNone && !bootstrap
		isUnlocked = isUnlocked && iface && authNone && bootstrap
	}
	message := "no host interfaces found"
	if len(parts) > 0 {
		message = strings.Join(parts, "; ")
	}
	message += "; KCS not exposed via Redfish on this platform (state unknown)"
	status := explorermodel.LockdownPartial
	switch {
	case isLocked:
		status = explorermodel.LockdownEnabled
	case isUnlocked:
		status = explorermodel.LockdownDisabled
	}
	return lockdown(status, message)
}

// bootOptionLabel is the display name of a boot option, else its Id.
func bootOptionLabel(opt jmap) string {
	if opt == nil {
		return "Not found"
	}
	if name, ok := jStr(opt, "DisplayName"); ok {
		return name
	}
	id, _ := jStr(opt, "Id")
	return id
}

// compareBootOptions is compare_boot_options.
func compareBootOptions(expected, actual jmap) *explorermodel.MachineSetupDiff {
	if expected != nil && actual != nil {
		expectedID, _ := jStr(expected, "Id")
		actualID, _ := jStr(actual, "Id")
		if expectedID == actualID {
			return nil
		}
	}
	return &explorermodel.MachineSetupDiff{
		Key:      "boot_first",
		Expected: bootOptionLabel(expected),
		Actual:   bootOptionLabel(actual),
	}
}

// uefiMACNeedle is uefi_mac_needle: "/MAC(00010A10A0FF,".
func uefiMACNeedle(mac nettype.MAC) string {
	return "/MAC(" + explorermodel.BaseMac(mac).String() + ","
}

type dellBootOptionMatch int

const (
	dellMatchNone dellBootOptionMatch = iota
	dellMatchHTTP
	dellMatchLinked
)

// dellBootOptionMatchKind is dell_boot_option_match.
func dellBootOptionMatchKind(option jmap, functionID string, expectedName *string) dellBootOptionMatch {
	related, _ := jArr(option, "RelatedItem")
	linked := slices.ContainsFunc(related, func(item any) bool { return odataID(asMap(item)) == functionID })
	if len(related) > 0 && !linked {
		return dellMatchNone
	}
	alias, _ := jStr(option, "Alias")
	name, hasName := jStr(option, "DisplayName")
	if alias == "Pxe" || (hasName && strings.HasPrefix(name, "PXE Device")) {
		return dellMatchNone
	}
	httpNameMatches := false
	if expectedName != nil && hasName {
		// Partition 1 must not match Partition 11.
		if suffix, ok := strings.CutPrefix(name, *expectedName); ok {
			httpNameMatches = suffix == "" || strings.HasPrefix(suffix, " - ")
		}
	}
	if httpNameMatches || (linked && alias == "UefiHttp") {
		return dellMatchHTTP
	}
	if linked {
		return dellMatchLinked
	}
	return dellMatchNone
}

// uefiHTTPBootOption finds the HTTP IPv4 boot option of the interface with
// this MAC on the GBx00 / Vera Rubin family:
// .../MAC(020304050607,0x1)/IPv4(0.0.0.0)/Uri()
func (s *exploredSystem) uefiHTTPBootOption(mac nettype.MAC) jmap {
	needle := uefiMACNeedle(mac)
	for _, opt := range s.bootOptions {
		if path, ok := jStr(opt, "UefiDevicePath"); ok &&
			strings.Contains(path, needle) && strings.Contains(path, "/IPv4(") && strings.HasSuffix(path, "/Uri()") {
			return opt
		}
	}
	return nil
}

// machineSetupStatus is machine_setup_status.
func machineSetupStatus(hw hwType, mgr *exploredManager, chassis *exploredChassisCollection, sys *exploredSystem,
	lockdownStatus *explorermodel.LockdownStatus, bootMAC *nettype.MAC) explorermodel.MachineSetupStatus {
	diffs := []explorermodel.MachineSetupDiff{}
	add := func(d *explorermodel.MachineSetupDiff) {
		if d != nil {
			diffs = append(diffs, *d)
		}
	}
	verify := func(attrs []biosAttr) {
		for _, expected := range attrs {
			add(sys.verifyBiosAttr(expected))
		}
	}
	secureBootMustBeOff := func() {
		if status, err := sys.secureBootStatus(); err == nil && status != nil && status.IsEnabled {
			diffs = append(diffs, explorermodel.MachineSetupDiff{Key: "SecureBoot", Expected: "false", Actual: "true"})
		}
	}
	bootByMACNeedle := func() {
		if bootMAC != nil {
			add(compareBootOptions(sys.uefiHTTPBootOption(*bootMAC), sys.bootOrderFirstOption()))
		}
	}
	bootByUefiPrefix := func() {
		if bootMAC != nil {
			add(sys.checkBootByUefiPrefix(*bootMAC))
		}
	}

	if lockdownStatus != nil && lockdownStatus.Status != explorermodel.LockdownEnabled {
		diffs = append(diffs, explorermodel.MachineSetupDiff{
			Key: "lockdown", Expected: "Enabled", Actual: lockdownStatus.Status.String(),
		})
	}

	switch hw {
	case hwLiteonPowerShelf, hwDeltaPowerShelf, hwNvSwitch, hwSushy:
	case hwGigaComputingAmi:
		verify(gigaComputingAmiExpectedBiosAttrs)
		bootByUefiPrefix()
	case hwViking:
		verify(vikingExpectedBiosAttrs)
		bootByUefiPrefix()
	case hwAmi, hwLenovoAmi:
		verify(lenovoAmiExpectedBiosAttrs)
		bootByUefiPrefix()
	case hwHpe:
		verify(hpeExpectedBiosAttrs)
		bootByUefiPrefix()
	case hwBluefield:
		verify(bluefieldExpectedBiosAttrs)

	case hwDell:
		verify(dellExpectedBiosAttrs)
		if mgr.dellAttributes != nil {
			attrs := jObj(mgr.dellAttributes, "Attributes")
			for _, kv := range [][2]string{
				{"WebServer.1.HostHeaderCheck", "Disabled"},
				{"IPMILan.1.Enable", "Enabled"},
				{"OS-BMC.1.AdminState", "Disabled"},
			} {
				actual, present := attrs[kv[0]]
				if !present {
					continue
				}
				text, isStr := actual.(string)
				if isStr && text == kv[1] {
					continue
				}
				if !isStr {
					text = "unexpected type"
				}
				diffs = append(diffs, explorermodel.MachineSetupDiff{Key: kv[0], Expected: kv[1], Actual: text})
			}
		}
		if bootMAC != nil {
			// HttpDev1Interface identifies the network device function for
			// this MAC. Check the first BootOrder option's own RelatedItem,
			// falling back to Dell's NIC description when that option
			// supplies no links.
			actual := sys.bootOrderFirstOption()
			var expected jmap
			if function := chassis.findFunctionByMAC(*bootMAC); function != nil {
				functionID, _ := jStr(function, "Id")
				if raw, present := sys.biosAttribute("HttpDev1Interface"); present {
					text, isStr := raw.(string)
					if !isStr || text != functionID {
						if !isStr {
							text = "unexpected type"
						}
						diffs = append(diffs, explorermodel.MachineSetupDiff{Key: "HttpDev1Interface", Expected: functionID, Actual: text})
					}
				}
				var expectedName *string
				if desc, ok := jStr(jPath(function, "Oem", "Dell", "DellNIC"), "DeviceDescription"); ok && strings.TrimSpace(desc) != "" {
					expectedName = ptr("HTTP Device 1: " + desc)
				}
				// Identified HTTP options take precedence over generic
				// links. Within either kind, prefer BootOrder's first option.
				candidates := make([]jmap, 0, len(sys.bootOptions)+1)
				if actual != nil {
					candidates = append(candidates, actual)
				}
				candidates = append(candidates, sys.bootOptions...)
				best := dellMatchNone
				for _, option := range candidates {
					kind := dellBootOptionMatchKind(option, odataID(function), expectedName)
					if kind != dellMatchNone && (best == dellMatchNone || kind < best) {
						best, expected = kind, option
					}
				}
			}
			add(compareBootOptions(expected, actual))
		}

	case hwLenovo:
		verify(lenovoExpectedBiosAttrs)
		if actual := sys.bootOrderFirstOption(); actual != nil {
			if name, _ := jStr(actual, "Name"); name != "Network" {
				diffs = append(diffs, explorermodel.MachineSetupDiff{Key: "boot_first_type", Expected: "Network", Actual: name})
			}
		}

	case hwLenovoGb300:
		verify(lenovoGb300ExpectedBiosAttrs)
		if bootMAC != nil {
			add(sys.checkBootByUefiPrefix(*bootMAC))
			add(sys.checkBootOptionEnabledByUefiPrefix(*bootMAC))
		}

	case hwSupermicro:
		// Supermicro attribute names carry a suffix ("IPv4HTTPSupport_009F",
		// "DeviceSelect_0034", "DeviceSelect_003D"): group the actual keys by
		// the part before the last underscore and check every key of an
		// expected prefix.
		byPrefix := map[string][]string{}
		for key := range jObj(sys.bios, "Attributes") {
			prefix := key
			if i := strings.LastIndexByte(key, '_'); i >= 0 {
				prefix = key[:i]
			}
			byPrefix[prefix] = append(byPrefix[prefix], key)
		}
		for _, expected := range supermicroExpectedBiosAttrPrefixes {
			keys := byPrefix[expected.key]
			slices.Sort(keys)
			for _, key := range keys {
				attr := expected
				attr.key = key
				add(sys.verifyBiosAttr(attr))
			}
		}
		if bootMAC != nil {
			const mellanox = "UEFI HTTP IPv4 Mellanox Network Adapter"
			const nvidia = "UEFI HTTP IPv4 Nvidia Network Adapter"
			macText := bootMAC.String()
			var expected jmap
			for _, opt := range sys.bootOptions {
				if name, ok := jStr(opt, "DisplayName"); ok &&
					(strings.Contains(name, mellanox) || strings.Contains(name, nvidia)) && strings.Contains(name, macText) {
					expected = opt
					break
				}
			}
			add(compareBootOptions(expected, sys.bootOrderFirstOption()))
		}

	case hwGb200:
		secureBootMustBeOff()
		verify(gb200ExpectedBiosAttrs)
		bootByMACNeedle()
	case hwVeraRubin:
		secureBootMustBeOff()
		verify(veraRubinExpectedBiosAttrs)
		bootByMACNeedle()
	case hwDgxGb300:
		// Platform-level expectations only: secure boot off and boot order
		// by MAC.
		secureBootMustBeOff()
		bootByMACNeedle()
	case hwSupermicroGb300:
		verify(supermicroGb300ExpectedBiosAttrs)
		bootByMACNeedle()
	}

	return explorermodel.MachineSetupStatus{IsDone: len(diffs) == 0, Diffs: diffs}
}
