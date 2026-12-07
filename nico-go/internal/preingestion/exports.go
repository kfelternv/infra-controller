package preingestion

import (
	"context"

	"github.com/NVIDIA/infra-controller/nico-go/internal/exploredb"
)

// ListHostFirmwareConfigs is `db::host_firmware_config::list_configs`: the
// `host_firmware_config` rows, which the site explorer merges over the
// configured firmware exactly as the preingestion manager does.
func ListHostFirmwareConfigs(ctx context.Context, q exploredb.Querier) ([]HostFirmwareConfig, error) {
	return listHostFirmwareConfigs(ctx, q)
}
