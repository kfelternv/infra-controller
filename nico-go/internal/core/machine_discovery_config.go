package core

// DiscoveryConfig is the part of Core's runtime config DiscoverMachine and
// the scout boot-interface selection read.
type DiscoveryConfig struct {
	// AllowInsecureDiscovery is `allow_insecure_discovery`: trust the
	// request's machine_interface_id instead of the peer address.
	AllowInsecureDiscovery bool
	// SiteExplorerCreateMachines is `site_explorer.create_machines`. nil is
	// Core's default, true.
	SiteExplorerCreateMachines *bool
	// AttestationEnabled is `attestation_enabled`. The attest-key challenge
	// it turns on for hosts is not ported and answers Unimplemented.
	AttestationEnabled bool
	// TpmRequired is `tpm_required`. nil is Core's default, true.
	TpmRequired *bool
	// BomValidationEnabled is `bom_validation.enabled`.
	BomValidationEnabled bool
	// NvlinkEnabled is `nvlink_config.enabled`.
	NvlinkEnabled bool
	// FnnAdminVpcEnabled is `fnn.admin_vpc.enabled`.
	FnnAdminVpcEnabled bool
	// ScoutBootInterfaceCorrectionEnabled turns on the scout boot interface
	// correction (discovery_primary_interface.go). Core's default is false.
	ScoutBootInterfaceCorrectionEnabled bool
}
