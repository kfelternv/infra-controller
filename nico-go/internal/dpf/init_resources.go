package dpf

// init_resources.go is the port of Core's DPF startup initialization: the
// part of initialize_dpf_resources (crates/api-core/src/setup.rs:1267) that
// follows the SDK build, and DpfSdk::create_initialization_objects and
// DpfSdk::cleanup_stale_pf1_interfaces (crates/dpf/src/sdk.rs), for the BF3
// and BF3 GB200 deployments.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"
)

const (
	// bfbNamePrefix is BFB_NAME_PREFIX (sdk.rs).
	bfbNamePrefix = "bf-bundle"
	// stalePf1InterfaceCleanupTimeout is
	// STALE_PF1_INTERFACE_CLEANUP_TIMEOUT (sdk.rs).
	stalePf1InterfaceCleanupTimeout = 2 * time.Minute
	// serviceInterfaceDeleteInitialPollInterval and
	// serviceInterfaceDeleteMaxPollInterval are
	// SERVICE_INTERFACE_DELETE_INITIAL_POLL_INTERVAL and
	// SERVICE_INTERFACE_DELETE_MAX_POLL_INTERVAL (sdk.rs).
	serviceInterfaceDeleteInitialPollInterval = time.Second
	serviceInterfaceDeleteMaxPollInterval     = 10 * time.Second
)

// buildInitConfig is build_dpf_init_config (setup.rs:1158) with
// build_dpf_interfaces_and_services (setup.rs:1100) for a BF3-class
// deployment: the interface inventory, the mandatory services built from
// it, and InitDpfResourcesConfigBuilder::build's validation
// (types.rs:273).
func (cfg *InitSiteConfig) buildInitConfig(displayName string, deployment initDeployment, deploymentType DeploymentType) (*initResourcesConfig, error) {
	interfaces := buildDeploymentDpuInterfaces(cfg.NumOfVfs)

	// DpfConfig::resolved_services_for (cfg/file.rs:2287): the deployment's
	// own `services` replaces the top-level table. BF3 and BF3 GB200 select
	// no extra service.
	written := cfg.Dpf.Services
	if deployment.services != nil {
		written = deployment.services
	}
	resolved, err := cfg.resolvedMandatoryServices(written)
	if err != nil {
		return nil, err
	}
	services := mandatoryServices(resolved, cfg.Dpf.DpuAgentBootstrapCa, interfaces, cfg.FmdsUseNodeTokens, cfg.Dpf.MultiClusterSupport)

	bfbURL := ""
	if deployment.bfbURL != nil {
		bfbURL = *deployment.bfbURL
	}
	// DpfConfig::resolved_bfcfg_parameters_for (cfg/file.rs:2318): the
	// site's list, then the deployment's.
	extraBfcfgParameters := append(append([]string{}, cfg.Dpf.ExtraBfcfgParameters...), deployment.extraBfcfgParameters...)

	config := &initResourcesConfig{
		displayName:                         displayName,
		deploymentType:                      deploymentType,
		bfbURL:                              bfbURL,
		flavorName:                          deployment.flavorName,
		deploymentName:                      deployment.deploymentName,
		services:                            services,
		interfaces:                          interfaces,
		numOfVfs:                            cfg.NumOfVfs,
		pfTotalSfReserved:                   cfg.Dpf.ResolvedPfTotalSfReserved(),
		additionalManagedSf:                 cfg.AdditionalManagedSf,
		maxActiveServiceVpcInterfacesPerDpu: cfg.MaxActiveServiceVpcInterfacesPerDpu,
		maxSfPerPf:                          deployment.maxSfPerPf,
		proxy:                               cfg.Dpf.Proxy,
		extraBfcfgParameters:                extraBfcfgParameters,
		enableDelayHostInit:                 deployment.enableDelayHostInit,
		enablePciSwitchEmulation:            cfg.Dpf.EnablePciSwitchEmulation,
	}
	// validate_initialization_config (sdk.rs:1782). Its registry-mirror
	// check has nothing to check: mirrors are refused before this point.
	if _, err := resolveInitializationInventory(config, ""); err != nil {
		return nil, fmt.Errorf("invalid %s DPF initialization configuration: %w", deployment.deploymentName, err)
	}
	return config, nil
}

// validateAfterRepository is the part of initialize_dpf_resources
// (setup.rs:1267) between the scoped-interface check and the SDK build:
// the deployments' identifiers and provisioning sources, then every
// deployment's initialization configuration, in Core's order ("bf3", then
// "bf3 GB200").
func (cfg *InitSiteConfig) validateAfterRepository() ([]*initResourcesConfig, error) {
	bf3, err := cfg.Dpf.bf3Deployment()
	if err != nil {
		return nil, err
	}
	if err := validateUniqueIdentifiers(bf3); err != nil {
		return nil, fmt.Errorf("invalid DPF deployment configuration: %w", err)
	}
	if err := validateProvisioningSources(bf3); err != nil {
		return nil, fmt.Errorf("invalid DPF deployment configuration: %w", err)
	}
	bf3Config, err := cfg.buildInitConfig("bf3", bf3, DeploymentBf3)
	if err != nil {
		return nil, err
	}
	gb200Config, err := cfg.buildInitConfig("bf3 GB200", bf3.bf3Gb200(), DeploymentBf3Gb200)
	if err != nil {
		return nil, err
	}
	return []*initResourcesConfig{bf3Config, gb200Config}, nil
}

// scopedServiceInterfaceNames is scoped_service_interface_names
// (setup.rs:1080): the interfaces that carry a node selector and a
// deployment-scope suffix.
func scopedServiceInterfaceNames(interfaces []initListedServiceInterface) []string {
	var names []string
	for _, iface := range interfaces {
		name := iface.Metadata.Name
		if name == "" || iface.Spec.Template.Spec.NodeSelector == nil {
			continue
		}
		for _, deploymentType := range []DeploymentType{DeploymentBf3, DeploymentBf3Gb200, DeploymentBf4Generic, DeploymentBf4Astra} {
			suffix := "-" + serviceInterfaceCRSuffix(deploymentType)
			if len(name) >= len(suffix) && name[len(name)-len(suffix):] == suffix {
				names = append(names, name)
				break
			}
		}
	}
	return names
}

// initListedServiceInterface is the part of a listed DPUServiceInterface
// the scoped-interface check reads.
type initListedServiceInterface struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     struct {
		Template struct {
			Spec struct {
				NodeSelector *struct{} `json:"nodeSelector"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// RejectUnscopedInitializationWithScopedInterfaces is
// reject_unscoped_initialization_with_scoped_interfaces (setup.rs:1047):
// with dpf.deployment_scoped_service_interfaces off, initialization must
// not recreate global interfaces beside deployment-scoped ones. Core runs
// it before it builds the SDK; InitializeResources runs it too.
func RejectUnscopedInitializationWithScopedInterfaces(ctx context.Context, client *Client, namespace string) error {
	slog.Info("Checking for scoped DPUServiceInterfaces before initializing unscoped interfaces", "namespace", namespace)
	var list struct {
		Items []initListedServiceInterface `json:"items"`
	}
	if err := client.List(ctx, ResourceDPUServiceInterface, namespace, "", &list); err != nil {
		return fmt.Errorf("failed to list DPF service interfaces: %w", KubeError(err))
	}
	scoped := scopedServiceInterfaceNames(list.Items)
	if len(scoped) == 0 {
		return nil
	}
	slog.Warn("Rejecting unscoped DPF initialization because scoped service interfaces exist", "service_interfaces", scoped)
	joined := scoped[0]
	for _, name := range scoped[1:] {
		joined += ", " + name
	}
	return fmt.Errorf("dpf.deployment_scoped_service_interfaces cannot be disabled while scoped DPUServiceInterfaces exist: %s", joined)
}

// InitializeResources is what initialize_dpf_resources (setup.rs:1267)
// does around and after the SDK build: the startup validations, then
// create_initialization_objects for the BF3 and the BF3 GB200 deployment,
// then the cleanup of the obsolete PF1 interface, whose failure is only
// logged.
//
// Core runs the validations before it builds the SDK, so before the shared
// BMC Secret is written. A caller that wants that order calls cfg.Validate
// and RejectUnscopedInitializationWithScopedInterfaces before Build; both
// run again here.
//
// Core does not call this path with DPF disabled (initialize_dpf_sdk
// returns no SDK); here that is an error. A setting Core accepts and this
// port does not build is an InitNotPortedError. Nothing is written before
// the validations pass.
func (s *SDK) InitializeResources(ctx context.Context, cfg *InitSiteConfig) error {
	if cfg == nil {
		return errors.New("DPF initialization needs a site configuration")
	}
	if !cfg.Dpf.IsEnabled() {
		return errors.New("DPF is disabled (dpf.enabled = false): there are no DPF resources to initialize")
	}
	if err := cfg.validateBeforeRepository(); err != nil {
		return err
	}
	// dpf.deployment_scoped_service_interfaces is off: on is not ported and
	// was refused above.
	if err := RejectUnscopedInitializationWithScopedInterfaces(ctx, s.client, s.namespace); err != nil {
		return err
	}
	configs, err := cfg.validateAfterRepository()
	if err != nil {
		return err
	}
	// Core builds the SDK's labeler from the same configuration. Here the
	// SDK was built by the caller, so a labeler that does not carry this
	// configuration's selector labels would write deployments that select
	// other nodes than the configuration names.
	if err := s.checkLabelerMatches(cfg); err != nil {
		return err
	}

	for _, config := range configs {
		if err := s.createInitializationObjects(ctx, config); err != nil {
			return fmt.Errorf("failed to initialize %s DPF deployment: %w", config.displayName, err)
		}
	}

	// Every deployment here is BF3-class and no BF4 deployment is
	// configured.
	if err := s.cleanupStalePf1Interfaces(ctx, configs, false); err != nil {
		slog.Warn("Failed to clean up obsolete PF1 interfaces", "error", err)
	}
	return nil
}

// checkLabelerMatches has no Core counterpart: Core cannot build an SDK
// whose labeler disagrees with the configuration it initializes from
// (setup.rs:1411).
func (s *SDK) checkLabelerMatches(cfg *InitSiteConfig) error {
	want := BuildDeploymentTypeLabels(cfg)
	for _, deploymentType := range []DeploymentType{DeploymentBf3, DeploymentBf3Gb200} {
		got, err := s.labeler.NodeLabelsForDeploymentType(deploymentType)
		if err != nil {
			return err
		}
		equal := len(got) == len(want[deploymentType])
		for key, value := range want[deploymentType] {
			if got[key] != value {
				equal = false
			}
		}
		if !equal {
			return ConfigError(fmt.Sprintf(
				"the DPF SDK's labeler selects %s nodes with %v, but the configuration being initialized selects them with %v; build the labeler with BuildDeploymentTypeLabels of the same configuration",
				deploymentType, got, want[deploymentType]))
		}
	}
	return nil
}

// createInitializationObjects is DpfSdk::create_initialization_objects
// (sdk.rs:2550) and create_initialization_objects_resolved (sdk.rs:2561)
// for a BFB-provisioned BF3-class deployment: the BFB, then the flavor,
// interfaces, services and deployment. BF3 has no extra-script ConfigMaps
// (extra_script_configmap_names, sdk.rs:528) and no Astra runtime
// ConfigMap check.
func (s *SDK) createInitializationObjects(ctx context.Context, config *initResourcesConfig) error {
	resolved, err := resolveInitializationInventory(config, s.namespace)
	if err != nil {
		return err
	}
	bfbName, err := s.createBfb(ctx, config.bfbURL)
	if err != nil {
		return err
	}
	return s.createFlavorServicesAndDeployment(ctx, config, resolved, bfbName)
}

// initBfbName is the BFB CR name create_bfb (sdk.rs:603) derives:
// "bf-bundle-" and the SHA-256 of the URL in hexadecimal.
func initBfbName(bfbURL string) string {
	digest := sha256.Sum256([]byte(bfbURL))
	return bfbNamePrefix + "-" + hex.EncodeToString(digest[:])
}

// createBfb is create_bfb (sdk.rs:603). A BFB that already exists is
// reused.
func (s *SDK) createBfb(ctx context.Context, bfbURL string) (string, error) {
	name := initBfbName(bfbURL)
	bfb := map[string]any{
		"apiVersion": ResourceBFB.APIVersion(),
		"kind":       ResourceBFB.Kind,
		"metadata":   initObjectMeta(name, s.namespace),
		"spec":       map[string]any{"url": bfbURL},
	}
	err := s.client.Create(ctx, ResourceBFB, s.namespace, bfb, nil)
	if err == nil {
		return name, nil
	}
	if apiErr, ok := asAPIError(err); ok && (apiErr.IsAlreadyExists() || apiErr.IsConflict()) {
		slog.Debug("BFB already exists, reusing", "bfb", name)
		return name, nil
	}
	return "", KubeError(err)
}

// createDpuFlavor is create_dpu_flavor (sdk.rs:715). The flavor's name
// carries a hash of its spec, so an existing flavor of that name is the
// same flavor and is reused, unless it is being deleted.
func (s *SDK) createDpuFlavor(ctx context.Context, config *initResourcesConfig, resolved initResolved) (string, error) {
	flavor, err := defaultFlavorWithTopology(initFlavorInputs{
		namespace:                s.namespace,
		proxy:                    config.proxy,
		deploymentType:           config.deploymentType,
		numOfVfs:                 config.numOfVfs,
		pfTotalSf:                resolved.pfTotalSf,
		extraBfcfgParameters:     config.extraBfcfgParameters,
		enableDelayHostInit:      config.enableDelayHostInit,
		enablePciSwitchEmulation: config.enablePciSwitchEmulation,
	})
	if err != nil {
		return "", err
	}
	name, err := flavor.uniqueName(config.flavorName)
	if err != nil {
		return "", err
	}
	flavor.Metadata.Name = name

	err = s.client.Create(ctx, ResourceDPUFlavor, s.namespace, flavor, nil)
	if err == nil {
		return name, nil
	}
	apiErr, ok := asAPIError(err)
	if !ok || !(apiErr.IsAlreadyExists() || apiErr.IsConflict()) {
		return "", KubeError(err)
	}
	var existing struct {
		Metadata ObjectMeta `json:"metadata"`
	}
	found, err := s.client.Get(ctx, ResourceDPUFlavor, s.namespace, name, &existing)
	if err != nil {
		return "", KubeError(err)
	}
	if !found {
		return "", InvalidState(fmt.Sprintf(
			"DPUFlavor %s disappeared after AlreadyExists conflict; will retry on next reconcile", name))
	}
	if existing.Metadata.DeletionTimestamp != nil {
		return "", InvalidState(fmt.Sprintf(
			"DPUFlavor %s is being deleted (has deletionTimestamp); cannot re-create until the old resource is fully removed", name))
	}
	slog.Debug("DPU flavor already exists", "flavor", name)
	return name, nil
}

// apply is the server-side apply the repository's apply methods run
// (repository/kube.rs): field manager FieldManager, forced.
func (s *SDK) apply(ctx context.Context, res Resource, object map[string]any) error {
	name, _ := object["metadata"].(map[string]any)["name"].(string)
	return KubeError(s.client.Apply(ctx, res, s.namespace, name, object, FieldManager, true))
}

// createFlavorServicesAndDeployment is
// create_flavor_services_and_deployment (sdk.rs:2372) with
// deployment_scoped_service_interfaces off: the flavor, the unscoped
// DPUServiceInterfaces, each service's template, configuration and NADs,
// then the DPUDeployment.
func (s *SDK) createFlavorServicesAndDeployment(ctx context.Context, config *initResourcesConfig, resolved initResolved, bfbName string) error {
	deploymentType := config.deploymentType
	deploymentNodeLabels, err := s.labeler.NodeLabelsForDeploymentType(deploymentType)
	if err != nil {
		return err
	}
	flavorName, err := s.createDpuFlavor(ctx, config, resolved)
	if err != nil {
		return err
	}

	// apply_service_interface_templates_with_scope (sdk.rs:2196), unscoped:
	// the legacy names, no selectors.
	for _, iface := range resolved.interfaces {
		if err := s.apply(ctx, ResourceDPUServiceInterface, buildServiceInterface(iface, s.namespace)); err != nil {
			slog.Error("Failed to apply DPUServiceInterfaces",
				"namespace", s.namespace, "deployment_type", deploymentType.String(),
				"deployment_scoped_service_interfaces", false, "error", err)
			return InvalidState(fmt.Sprintf(
				"failed to apply DPUServiceInterfaces (%s); resolve the apply failure, then retry initialization. If a scoped migration was in progress, legacy interfaces may have been removed and replacements may be only partially created", err))
		}
	}

	// Each deployment has its own service and NAD CRs, suffixed by
	// deployment type; BF3 keeps the unsuffixed names.
	suffix := deploymentCRSuffix(deploymentType)
	nadRename := serviceNADRenames(config.services, suffix)
	for _, service := range config.services {
		if err := s.apply(ctx, ResourceDPUServiceTemplate, buildServiceTemplate(service, s.namespace, suffix)); err != nil {
			return err
		}
		if err := s.apply(ctx, ResourceDPUServiceConfiguration, buildServiceConfiguration(service, s.namespace, suffix, nadRename)); err != nil {
			return err
		}
		for _, nad := range service.serviceNADs {
			if err := s.apply(ctx, ResourceDPUServiceNAD, buildServiceNAD(nad, s.namespace, suffix)); err != nil {
				return err
			}
		}
	}

	deployment := buildDeployment(config.services, config.deploymentName, bfbName, flavorName, s.namespace,
		resolved.interfaces, deploymentNodeLabels, deploymentType)
	return s.apply(ctx, ResourceDPUDeployment, deployment)
}

// cleanupStalePf1Interfaces is DpfSdk::cleanup_stale_pf1_interfaces
// (sdk.rs:2613) for unscoped BF3-class deployments: it deletes NICo's
// obsolete static pf1hpf DPUServiceInterface and waits until DPF has
// removed it. Lookup, deletion and polling share one two-minute deadline.
// With a BF4 deployment configured the shared interface stays.
func (s *SDK) cleanupStalePf1Interfaces(ctx context.Context, configs []*initResourcesConfig, bf4Configured bool) error {
	var names []string
	for _, config := range configs {
		if config.deploymentType != DeploymentBf3 && config.deploymentType != DeploymentBf3Gb200 {
			continue
		}
		resolved, err := resolveInitializationInventory(config, s.namespace)
		if err != nil {
			return err
		}
		for _, iface := range resolved.interfaces {
			if iface.name == "pf1hpf" {
				// An explicit request protects the shared interface for
				// every unscoped deployment.
				return nil
			}
		}
		if bf4Configured {
			continue
		}
		names = append(names, "pf1hpf")
	}
	sort.Strings(names)
	deduplicated := names[:0]
	for _, name := range names {
		if len(deduplicated) == 0 || deduplicated[len(deduplicated)-1] != name {
			deduplicated = append(deduplicated, name)
		}
	}
	names = deduplicated
	if len(names) == 0 {
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(ctx, stalePf1InterfaceCleanupTimeout)
	defer cancel()
	err := s.deleteAndAwaitServiceInterfaces(cleanupCtx, names)
	if err != nil && cleanupCtx.Err() != nil && ctx.Err() == nil {
		return Timeout("stale PF1 interface cleanup", fmt.Sprintf(
			"PF1 interfaces %s in namespace %s were not cleaned up within two minutes",
			initFmtQuoted(names), s.namespace))
	}
	return err
}

// serviceInterfaceExists is DpuServiceInterfaceRepository::get reduced to
// presence.
func (s *SDK) serviceInterfaceExists(ctx context.Context, name string) (bool, error) {
	var existing struct {
		Metadata ObjectMeta `json:"metadata"`
	}
	found, err := s.client.Get(ctx, ResourceDPUServiceInterface, s.namespace, name, &existing)
	return found, KubeError(err)
}

// deleteAndAwaitServiceInterfaces is the body cleanup_stale_pf1_interfaces
// runs under its deadline: delete each interface that exists, then
// wait_for_service_interface_deletions (sdk.rs:2213), which polls until
// none is left, doubling its interval from one second up to ten.
func (s *SDK) deleteAndAwaitServiceInterfaces(ctx context.Context, names []string) error {
	for _, name := range names {
		exists, err := s.serviceInterfaceExists(ctx, name)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		slog.Info("Deleting obsolete PF1 interface and waiting for DPF cleanup",
			"namespace", s.namespace, "service_interface", name)
		// The repository's delete treats an interface that is already gone
		// as deleted.
		err = s.client.Delete(ctx, ResourceDPUServiceInterface, s.namespace, name, nil)
		if apiErr, ok := asAPIError(err); ok && apiErr.IsNotFound() {
			err = nil
		}
		if err != nil {
			return KubeError(err)
		}
	}

	pollInterval := serviceInterfaceDeleteInitialPollInterval
	for {
		remaining := false
		for _, name := range names {
			exists, err := s.serviceInterfaceExists(ctx, name)
			if err != nil {
				return err
			}
			remaining = remaining || exists
		}
		if !remaining {
			return nil
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		pollInterval *= 2
		if pollInterval > serviceInterfaceDeleteMaxPollInterval {
			pollInterval = serviceInterfaceDeleteMaxPollInterval
		}
	}
}
