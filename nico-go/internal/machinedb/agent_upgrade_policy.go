package machinedb

import (
	"context"

	"github.com/NVIDIA/infra-controller/nico-go/internal/machinemodel"
)

// dpu_agent_upgrade_policy::set (crates/api-db/src/dpu_agent_upgrade_policy.rs:38)
const sqlSetDpuAgentUpgradePolicy = "INSERT INTO dpu_agent_upgrade_policy VALUES ($1)"

// SetDpuAgentUpgradePolicy is dpu_agent_upgrade_policy::set
// (dpu_agent_upgrade_policy.rs:38): it stores the policy under its Display
// name ("Off", "UpOnly", "UpDown").
func SetDpuAgentUpgradePolicy(ctx context.Context, q Querier, policy machinemodel.AgentUpgradePolicy) error {
	return execute(ctx, q, sqlSetDpuAgentUpgradePolicy, string(policy))
}
