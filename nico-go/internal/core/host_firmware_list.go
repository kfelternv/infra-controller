package core

import (
	"context"
	"sort"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// ListHostFirmware is handlers::firmware::list_host_firmware
// (crates/api-core/src/handlers/firmware.rs:100): one entry per default
// firmware of every component of every vendor and model in the effective host
// firmware catalog (the configured catalog with the host_firmware_configs
// overrides, effective_host_firmware_snapshot, firmware.rs:88).
//
// Core walks two HashMaps, so its entry order is unspecified; here the models
// are in catalog key order and the components of a model in stored-name
// order.
func (s *Server) ListHostFirmware(ctx context.Context, _ *pb.ListHostFirmwareRequest) (*pb.ListHostFirmwareResponse, error) {
	overrides, err := preingestion.ListHostFirmwareConfigs(ctx, s.db)
	if err != nil {
		return nil, dbErr(err)
	}
	config := s.cfg.Firmware
	if config == nil {
		config = preingestion.NewFirmwareConfig("", nil, nil)
	}
	snapshot := config.CreateSnapshotWithOverrides(overrides)

	out := &pb.ListHostFirmwareResponse{}
	for _, entry := range snapshot.Values() {
		components := make([]explorermodel.FirmwareComponentType, 0, len(entry.Components))
		for component := range entry.Components {
			components = append(components, component)
		}
		sort.Slice(components, func(a, b int) bool { return components[a] < components[b] })
		for _, component := range components {
			info := entry.Components[component]
			if info == nil {
				continue
			}
			// current_version_reported_as.map(|x| x.as_str()).unwrap_or("UNSPECIFIED")
			inventoryNameRegex := "UNSPECIFIED"
			if info.CurrentVersionReportedAs != nil {
				inventoryNameRegex = info.CurrentVersionReportedAs.String()
			}
			for _, firmware := range info.KnownFirmware {
				if !firmware.Default {
					continue
				}
				out.Available = append(out.Available, &pb.AvailableHostFirmware{
					Vendor:             entry.Vendor.String(),
					Model:              entry.Model,
					Type:               component.String(),
					InventoryNameRegex: inventoryNameRegex,
					Version:            firmware.Version,
					NeedsExplicitStart: entry.ExplicitStartNeeded,
				})
			}
		}
	}
	return out, nil
}
