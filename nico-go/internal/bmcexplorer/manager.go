package bmcexplorer

import (
	"context"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// This file ports crates/bmc-explorer/src/manager.rs, inventories.rs and
// component_integrity.rs.

// managerConfig is manager::Config.
type managerConfig struct {
	needHostInterfaces            bool
	needOemDellAttributes         bool
	needOemLenovoSecurityService  bool
	needOemSupermicroKcsInterface bool
	needOemSupermicroSysLockdown  bool
	needOemAmiConfigBmc           bool
}

// exploredManager is ExploredManager.
type exploredManager struct {
	manager           jmap
	ethInterfaces     []jmap
	ipmiPort          *uint16
	hostInterfaces    []jmap
	hasHostInterfaces bool
	dellAttributes    jmap
	lenovoSecurity    jmap
	supermicroKcs     jmap
	supermicroLock    jmap
	amiConfigBmc      jmap
}

// enabledIPMIPort is enabled_ipmi_port; a port outside u16 is ignored.
func enabledIPMIPort(ipmi jmap) *uint16 {
	if enabled, ok := jBool(ipmi, "ProtocolEnabled"); !ok || !enabled {
		return nil
	}
	port, ok := jInt(ipmi, "Port")
	if !ok || port < 0 || port > 65535 {
		return nil
	}
	return ptr(uint16(port))
}

// exploreManager is ExploredManager::explore.
func exploreManager(ctx context.Context, bmc *nvBmc, manager jmap, cfg managerConfig) (*exploredManager, *crawlErr) {
	out := &exploredManager{manager: manager}

	ethNav := jObj(manager, "EthernetInterfaces")
	if ethNav == nil {
		return nil, notProvided("manager ethernet interfaces")
	}
	collection, err := bmc.expandProperty(ctx, ethNav)
	if err != nil {
		return nil, nvCtx("manager ethernet interfaces", err)
	}
	if out.ethInterfaces, err = bmc.resolveMembers(ctx, collection, nil); err != nil {
		return nil, nvCtx("manager ethernet interfaces members", err)
	}

	if cfg.needHostInterfaces {
		if nav := jObj(manager, "HostInterfaces"); nav != nil {
			collection, err := bmc.expandProperty(ctx, nav)
			if err != nil {
				return nil, nvCtx("host interfaces collection", err)
			}
			members, err := bmc.resolveMembers(ctx, collection, nil)
			if err != nil {
				return nil, nvCtx("host interfaces collection members", err)
			}
			out.hostInterfaces, out.hasHostInterfaces = members, true
		}
	}

	if cfg.needOemDellAttributes {
		attrs, err := fetchDellAttributes(ctx, bmc, manager)
		if err != nil {
			return nil, nvCtx("Dell OEM Attributes", err)
		}
		out.dellAttributes = attrs
	}

	if cfg.needOemLenovoSecurityService {
		if nav := jObj(jPath(manager, "Oem", "Lenovo"), "Security"); nav != nil {
			security, err := bmc.navGet(ctx, nav)
			if err != nil {
				return nil, nvCtx("Lenovo OEM security service", err)
			}
			out.lenovoSecurity = security
		}
	}

	if cfg.needOemSupermicroKcsInterface || cfg.needOemSupermicroSysLockdown {
		if smc := jPath(manager, "Oem", "Supermicro"); smc != nil {
			if cfg.needOemSupermicroKcsInterface {
				if nav := jObj(smc, "KCSInterface"); nav != nil {
					kcs, err := bmc.navGet(ctx, nav)
					if err != nil {
						return nil, nvCtx("Supermicro KCS Interface", err)
					}
					out.supermicroKcs = kcs
				}
			}
			if cfg.needOemSupermicroSysLockdown {
				if nav := jObj(smc, "SysLockdown"); nav != nil {
					lock, err := bmc.navGet(ctx, nav)
					if err != nil {
						return nil, nvCtx("Supermicro SysLockdown", err)
					}
					out.supermicroLock = lock
				}
			}
		}
	}

	if cfg.needOemAmiConfigBmc {
		// AMI puts the ConfigBMC path right in the Oem object:
		// {"Oem":{"Ami":{...},"ConfigBMC":"/redfish/v1/Managers/Self/Oem/ConfigBMC"}}
		oem := jObj(manager, "Oem")
		if jHas(oem, "Ami") {
			if path, ok := jStr(oem, "ConfigBMC"); ok {
				config, err := bmc.expandID(ctx, path)
				if err != nil {
					return nil, nvCtx("AMI manager ConfigBMC OEM", err)
				}
				out.amiConfigBmc = config
			}
		}
	}

	if nav := jObj(manager, "NetworkProtocol"); nav != nil {
		protocol, err := bmc.navGet(ctx, nav)
		if err != nil {
			return nil, nvCtx("manager network protocol", err)
		}
		if ipmi := jObj(protocol, "IPMI"); ipmi != nil {
			out.ipmiPort = enabledIPMIPort(ipmi)
		}
	}
	return out, nil
}

// fetchDellAttributes is Manager::oem_dell_attributes: the DellAttributes
// resource linked for this manager, else the conventional path.
func fetchDellAttributes(ctx context.Context, bmc *nvBmc, manager jmap) (jmap, *nvErr) {
	managerID, _ := jStr(manager, "Id")
	if links, ok := jArr(jPath(manager, "Links", "Oem", "Dell"), "DellAttributes"); ok {
		for _, l := range links {
			nav := asMap(l)
			if nav == nil || lastSegment(odataID(nav)) != managerID {
				continue
			}
			return bmc.navGet(ctx, nav)
		}
	}
	if jPath(manager, "Oem", "Dell") == nil {
		return nil, nil
	}
	return bmc.expandID(ctx, odataID(manager)+"/Oem/Dell/DellAttributes/"+managerID)
}

// toModel is ExploredManager::to_model.
func (m *exploredManager) toModel() (explorermodel.Manager, *crawlErr) {
	id, _ := jStr(m.manager, "Id")
	out := explorermodel.Manager{
		ID:              id,
		IPMIPort:        m.ipmiPort,
		Model:           jStrPtr(m.manager, "Model"),
		FirmwareVersion: jStrPtr(m.manager, "FirmwareVersion"),
	}
	for _, iface := range m.ethInterfaces {
		// Only a disabled interface may carry an unparsable MAC.
		model, err := ethernetInterfaceToModel(iface, false)
		if err != nil {
			return out, err
		}
		out.EthernetInterfaces = append(out.EthernetInterfaces, model)
	}
	return out, nil
}

// exploreInventories is ExploredInventories::explore: the UpdateService
// firmware inventory members.
func exploreInventories(ctx context.Context, root *nvServiceRoot) ([]jmap, *crawlErr) {
	nav := root.rootNav("UpdateService")
	if nav == nil {
		return nil, notProvided("update service")
	}
	service, err := root.bmc.navGet(ctx, nav)
	if err != nil {
		return nil, nvCtx("update service", err)
	}
	fwNav := jObj(service, "FirmwareInventory")
	if fwNav == nil {
		return nil, nil
	}
	members, err := root.bmc.collectionMembers(ctx, fwNav)
	if err != nil {
		return nil, nvCtx("firmware inventories", err)
	}
	return members, nil
}

// inventoriesToModel is ExploredInventories::to_model: the firmware
// inventory followed by one entry per collected drive.
func inventoriesToModel(members []jmap, hw hwType, drives []exploredDrive) []explorermodel.Service {
	service := explorermodel.Service{ID: "FirmwareInventory"}
	for _, inv := range members {
		id, _ := jStr(inv, "Id")
		entry := explorermodel.Inventory{
			ID:          id,
			Description: jStrPtr(inv, "Description"),
			ReleaseDate: jStrPtr(inv, "ReleaseDate"),
		}
		if v, ok := jStr(inv, "Version"); ok {
			switch hw {
			case hwLenovo:
				// Lenovo prepends the last two characters of their
				// "Build/Vendor" ID and a dash to most versions.
				v = v[strings.LastIndexByte(v, '-')+1:]
			case hwGb200:
				// BMC firmware gets prepended with "GB200Nvl-" (L, not 1).
				v = strings.TrimPrefix(v, "GB200Nvl-")
			case hwSupermicro:
				v = supermicroFirmwareVersion(v)
			}
			entry.Version = &v
		}
		service.Inventories = append(service.Inventories, entry)
	}
	service.Inventories = append(service.Inventories, drivesToModel(drives)...)
	return []explorermodel.Service{service}
}

// componentIntegrity is ExploredComponentIntegrity: the collected members,
// or failed when an advertised collection could not be read.
type componentIntegrity struct {
	members    []jmap
	advertised bool
	failed     bool
}

// exploreComponentIntegrity is ExploredComponentIntegrity::explore. A
// failure never fails the exploration.
func exploreComponentIntegrity(ctx context.Context, root *nvServiceRoot) componentIntegrity {
	nav := jObj(root.root, "ComponentIntegrity")
	if nav == nil {
		return componentIntegrity{}
	}
	collection, err := root.bmc.navGet(ctx, nav)
	if err != nil {
		return componentIntegrity{failed: true}
	}
	members, err := root.bmc.resolveMembers(ctx, collection, nil)
	if err != nil {
		return componentIntegrity{failed: true}
	}
	return componentIntegrity{members: members, advertised: true}
}

// toModel is ExploredComponentIntegrity::to_model: an incomplete member makes
// the whole inventory unavailable.
func (c componentIntegrity) toModel() (entries []explorermodel.ComponentIntegrityEntry, unavailable bool) {
	if c.failed {
		return nil, true
	}
	if !c.advertised {
		return nil, false
	}
	entries = make([]explorermodel.ComponentIntegrityEntry, 0, len(c.members))
	for _, m := range c.members {
		kind, _ := jStr(m, "ComponentIntegrityType")
		enabled, hasEnabled := jBool(m, "ComponentIntegrityEnabled")
		switch kind {
		case "SPDM", "TPM", "TCM", "TPCM", "OEM":
		default:
			return nil, true
		}
		if !hasEnabled {
			return nil, true
		}
		id, _ := jStr(m, "Id")
		entries = append(entries, explorermodel.ComponentIntegrityEntry{
			ID: id, ComponentIntegrityType: kind, ComponentIntegrityEnabled: enabled,
		})
	}
	return entries, false
}
