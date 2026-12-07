package server

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/core"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	"github.com/NVIDIA/infra-controller/nico-go/internal/rackcontroller"
	"github.com/NVIDIA/infra-controller/nico-go/internal/rms"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// Core's RMS client and component manager (crates/api-core/src/setup.rs:397
// and :815), as far as they are ported: the RMS client of `[rms]`, and the
// NV switch backend of `[component_manager]` when it is `rms`.
//
// Who gets them here: the preingestion manager (NVOS password rotation,
// setup.rs:2830), the switch state controller (setup.rs:2666), the rack
// state controller (setup.rs:2618-2621) and the RotateCredential RPC.
//
// Who gets them in Core and not here, because the backend part they call is
// not ported:
//   - the power shelf state controller (setup.rs:2576; RmsBackend as
//     PowerShelfManager, rms.rs:2529: power state polling of ready shelves,
//     power control and firmware),
//   - the machine state controller (setup.rs:2314; RmsBackend as
//     ComputeTrayManager, rms.rs:6320: rack maintenance of compute trays),
//   - the preingestion manager's rack firmware (setup.rs:2836;
//     preingestion-manager rack_firmware.rs with the compute tray backend),
//   - site explorer's machine location reconciler (setup.rs:428;
//     rms::rms_machine_info_provider, rms.rs:1378),
//   - the NvLink manager (setup.rs:2712),
//   - the component manager RPCs of the API (setup.rs:926).

// componentManagerResources is what buildComponentManager built: both nil
// for a site without `[rms]` and `[component_manager]`.
type componentManagerResources struct {
	// rmsClient is Core's `rms_client`: nil without `[rms].api_url`.
	rmsClient *rms.Client
	// backend is Core's `component_manager` (its `nv_switch`): nil when the
	// section is absent or the manager could not be built.
	backend *componentmanager.RmsBackend
}

// Close closes the RMS connection.
func (r componentManagerResources) Close() {
	if r.rmsClient != nil {
		_ = r.rmsClient.Close()
	}
}

// switchManager is the manager as the switch state controller and the
// RotateCredential RPC take it: an untyped nil for Core's None.
func (r componentManagerResources) switchManager() componentmanager.Manager {
	if r.backend == nil {
		return nil
	}
	return r.backend
}

// rackManager is the manager as the rack state handler takes it: an untyped
// nil for Core's None.
func (r componentManagerResources) rackManager() componentmanager.RackManager {
	if r.backend == nil {
		return nil
	}
	return r.backend
}

// rmsUpdateBackend stands for Core's NvosUpdateManager and
// RackFirmwareUpdateManager, which setup.rs builds from the RMS client
// (setup.rs:397). Neither has a ported operation: the rack handler returns a
// not-ported error where Core would call one, and "RMS client not configured"
// only when there is no RMS client, as Core does.
type rmsUpdateBackend struct{}

// rackServices are the rack state handler's backends
// (RackStateHandlerServices, setup.rs:2600): all nil without `[rms]` and
// `[component_manager]`.
func (r componentManagerResources) rackServices(credentials secrets.CredentialManager, switchMtlsServices []componentmanager.SwitchMtlsService) rackcontroller.Services {
	services := rackcontroller.Services{
		ComponentManager:   r.rackManager(),
		Credentials:        credentials,
		SwitchMtlsServices: switchMtlsServices,
	}
	if r.rmsClient != nil {
		services.NvosUpdateManager = rmsUpdateBackend{}
		services.RackFirmwareUpdateManager = rmsUpdateBackend{}
	}
	return services
}

// preingestion is PreingestionManager::with_component_manager
// (setup.rs:2830): nil without a component manager.
func (r componentManagerResources) preingestion(credentials secrets.CredentialManager) *preingestion.ComponentManager {
	if r.backend == nil {
		return nil
	}
	return &preingestion.ComponentManager{Manager: r.backend, Credentials: credentials}
}

// credentialRotation is what the RotateCredential RPC needs
// (crates/api-core/src/handlers/credential_rotation.rs:136).
func (r componentManagerResources) credentialRotation(credentials secrets.CredentialManager) core.CredentialRotationDeps {
	deps := core.CredentialRotationDeps{Credentials: credentials}
	if r.backend != nil {
		deps.ComponentManager = r.backend
	}
	return deps
}

// rmsClientConfig is the `[rms]` section as Core hands it to librms
// (setup.rs:400): ok is false without an API URL.
func (c *Config) rmsClientConfig() (config rms.Config, ok bool) {
	if c.Rms == nil || c.Rms.APIURL == nil || *c.Rms.APIURL == "" {
		return rms.Config{}, false
	}
	return rms.Config{
		APIURL:     *c.Rms.APIURL,
		RootCAPath: c.Rms.RootCaPath,
		ClientCert: c.Rms.ClientCert,
		ClientKey:  c.Rms.ClientKey,
		// RmsConfig::enforce_tls defaults to true
		// (crates/rack-controller/src/config.rs:62).
		EnforceTLS: deref(c.Rms.EnforceTLS, true),
	}, true
}

// rmsRackProfiles is the part of `[rack_profiles]` the RMS node descriptors
// read.
func rmsRackProfiles(profiles rackcontroller.RackProfileConfig) map[string]componentmanager.RmsRackProfile {
	capability := func(c rackcontroller.RackCapability) componentmanager.RmsCapability {
		return componentmanager.RmsCapability{Vendor: c.Vendor, Attributes: c.Attributes}
	}
	out := make(map[string]componentmanager.RmsRackProfile, len(profiles))
	for id, profile := range profiles {
		out[id] = componentmanager.RmsRackProfile{
			ProductFamily: profile.ProductFamily,
			Attributes:    profile.Attributes,
			Compute:       capability(profile.RackCapabilities.Compute),
			Switch:        capability(profile.RackCapabilities.Switch),
			PowerShelf:    capability(profile.RackCapabilities.PowerShelf),
		}
	}
	return out
}

// componentManagerBackends checks the three backend selectors as
// build_component_manager does (component_manager.rs:774): Core builds the
// three backends all or nothing, so a selector that cannot be built leaves
// the site without a component manager. The error text of a missing
// dependency is Core's; a backend this port does not have is an error that
// names the Rust source.
func (c *Config) componentManagerBackends(haveRms bool) error {
	cm := c.ComponentManager
	switch backend := deref(cm.NvSwitchBackend, "rms"); backend {
	case "rms":
		if !haveRms {
			return errors.New("invalid argument: nv_switch_backend is 'rms' but RMS client is not configured")
		}
	case "nsm":
		if len(cm.Nsm) == 0 {
			return errors.New("invalid argument: nv_switch_backend is 'nsm' but [component_manager.nsm] config is missing")
		}
		return errors.New("not ported to nico-go: crates/component-manager/src/nsm.rs NsmSwitchBackend (nv_switch_backend = \"nsm\")")
	default:
		return fmt.Errorf("not ported to nico-go: crates/component-manager/src/mock.rs MockNvSwitchManager (nv_switch_backend = %q)", backend)
	}
	switch backend := deref(cm.PowerShelfBackend, "rms"); backend {
	case "rms":
		if !haveRms {
			return errors.New("invalid argument: power_shelf_backend is 'rms' but RMS client is not configured")
		}
	case "psm":
		if len(cm.Psm) == 0 {
			return errors.New("invalid argument: power_shelf_backend is 'psm' but [component_manager.psm] config is missing")
		}
	}
	if deref(cm.ComputeTrayBackend, "rms") == "rms" && !haveRms {
		return errors.New("invalid argument: compute_tray_backend is 'rms' but RMS client is not configured")
	}
	return nil
}

// buildComponentManager is the RMS client and component manager part of
// Core's setup (setup.rs:397-441 and 815-866). A component manager that
// cannot be built is logged and left out, as in Core; only an RMS URL that
// does not parse is an error.
func buildComponentManager(cfg *Config, pool *sql.DB) (componentManagerResources, error) {
	var out componentManagerResources
	if rmsConfig, ok := cfg.rmsClientConfig(); ok {
		client, err := rms.NewClient(rmsConfig)
		if err != nil {
			return out, err
		}
		out.rmsClient = client
	}

	if cfg.ComponentManager == nil {
		slog.Info("No [component_manager] config found; component manager RPCs will be unavailable")
		return out, nil
	}
	if err := cfg.componentManagerBackends(out.rmsClient != nil); err != nil {
		slog.Error("Component manager NOT initialized; failed to build one of the nv-switch / power-shelf / compute-tray backends",
			"error", err)
		return out, nil
	}
	_, site, err := cfg.rackControllerConfig()
	if err != nil {
		return out, err
	}
	out.backend = componentmanager.NewRmsBackend(out.rmsClient, pool, rmsRackProfiles(site.RackProfiles))
	slog.Info("Component manager configured",
		"nv_switch_backend", out.backend.NvSwitchName(),
		"power_shelf_backend", deref(cfg.ComponentManager.PowerShelfBackend, "rms"),
		"compute_tray_backend", deref(cfg.ComponentManager.ComputeTrayBackend, "rms"),
		"ported", "nv_switch backend only (switch certificates, mTLS disable, scale-up fabric manager, slot and tray, NVOS password rotation)")
	return out, nil
}
