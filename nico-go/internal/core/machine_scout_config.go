package core

// ScoutConfig is the part of Core's runtime config ForgeAgentControl, RebootCompleted and CleanupMachineCompleted read.
type ScoutConfig struct {
	// SvpcEnabled is `is_svpc_enabled()` (`ewethers_config.svpc_enabled`).
	// With it and Config.EwethersEnabled both set, ForgeAgentControl builds
	// SuperNIC (DPA) commands for hosts in the DPA states; that path is not
	// ported and answers Unimplemented. Otherwise those states get Noop, as
	// in Core.
	SvpcEnabled bool
}
