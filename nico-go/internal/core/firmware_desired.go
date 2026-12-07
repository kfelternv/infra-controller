package core

import (
	"context"

	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// GetDesiredFirmwareVersions is handlers::firmware::get_desired_firmware_versions
// (crates/api-core/src/handlers/firmware.rs:131): one entry per vendor and
// model of the effective host firmware catalog, with the default version of
// each component.
//
// Core returns the entries in HashMap order; here they are in catalog key
// order ("{vendor}:{model lowercased}").
func (s *Server) GetDesiredFirmwareVersions(ctx context.Context, _ *pb.GetDesiredFirmwareVersionsRequest) (*pb.GetDesiredFirmwareVersionsResponse, error) {
	// effective_host_firmware_snapshot (:88)
	overrides, err := preingestion.ListHostFirmwareConfigs(ctx, s.db)
	if err != nil {
		return nil, dbErr(err)
	}
	config := s.cfg.Firmware
	if config == nil {
		config = preingestion.NewFirmwareConfig("", nil, nil)
	}
	snapshot := config.CreateSnapshotWithOverrides(overrides)

	// load_desired_firmware_version_entries (:143)
	entries := []*pb.DesiredFirmwareVersionEntry{}
	for _, firmware := range snapshot.Values() {
		// DesiredFirmwareVersions::from(Firmware) (api-model firmware.rs:40):
		// the first known firmware marked default, per component. The
		// component type serializes as its lowercase name.
		versions := map[string]string{}
		for componentType, component := range firmware.Components {
			for _, known := range component.KnownFirmware {
				if known.Default {
					versions[string(componentType)] = known.Version
					break
				}
			}
		}
		entries = append(entries, &pb.DesiredFirmwareVersionEntry{
			Vendor:            firmware.Vendor.String(),
			Model:             firmware.Model,
			ComponentVersions: versions,
		})
	}
	return &pb.GetDesiredFirmwareVersionsResponse{Entries: entries}, nil
}
