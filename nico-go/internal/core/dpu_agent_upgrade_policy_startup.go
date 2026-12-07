package core

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinedb"
	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// ParseAgentUpgradePolicyChoice is the serde decoding of
// `initial_dpu_agent_upgrade_policy`: AgentUpgradePolicyChoice
// (crates/api-model/src/firmware.rs:757, `rename_all = "snake_case"`)
// converted with `From<AgentUpgradePolicyChoice> for AgentUpgradePolicy`
// (crates/api-model/src/machine/upgrade_policy.rs:100).
func ParseAgentUpgradePolicyChoice(value string) (machinemodel.AgentUpgradePolicy, error) {
	switch value {
	case "off":
		return machinemodel.AgentUpgradePolicyOff, nil
	case "up_only":
		return machinemodel.AgentUpgradePolicyUpOnly, nil
	case "up_down":
		return machinemodel.AgentUpgradePolicyUpDown, nil
	}
	return "", fmt.Errorf("unknown variant `%s`, expected one of `off`, `up_only`, `up_down`", value)
}

// StoreInitialDpuAgentUpgradePolicy is
// db_init::store_initial_dpu_agent_upgrade_policy
// (crates/api-core/src/db_init.rs:1396), which setup.rs (:2041) runs on
// every startup: when no policy was ever stored it stores the configured
// one; nil is Core's default, UpDown.
func (s *Server) StoreInitialDpuAgentUpgradePolicy(ctx context.Context, initial *machinemodel.AgentUpgradePolicy) error {
	policy := machinemodel.AgentUpgradePolicyUpDown
	if initial != nil {
		policy = *initial
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		_, found, err := machinedb.GetDpuAgentUpgradePolicy(ctx, tx)
		if err != nil {
			return machineStatus(err)
		}
		// Only set if the very first time, it's the initial policy
		if !found {
			if err := machinedb.SetDpuAgentUpgradePolicy(ctx, tx, policy); err != nil {
				return machineStatus(err)
			}
			slog.Debug("Initialized DPU agent upgrade policy", "initial_policy", string(policy))
		}
		return nil
	})
}
