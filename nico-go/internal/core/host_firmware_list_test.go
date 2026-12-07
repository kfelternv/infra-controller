package core

import (
	"context"
	"regexp"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/preingestion"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

func TestListHostFirmware(t *testing.T) {
	shared := newTestServer(t)
	version := func(v string, isDefault bool) preingestion.FirmwareEntry {
		return preingestion.FirmwareEntry{Version: v, Default: isDefault}
	}
	const model = "HostFwList Test R760"
	cfg := shared.cfg
	cfg.Firmware = preingestion.NewFirmwareConfig("", []*preingestion.Firmware{{
		Vendor:              explorermodel.BMCVendorDell,
		Model:               model,
		ExplicitStartNeeded: true,
		Components: map[explorermodel.FirmwareComponentType]*preingestion.FirmwareComponent{
			// Every default entry is listed; a component without one is not.
			explorermodel.FirmwareBmc: {
				CurrentVersionReportedAs: regexp.MustCompile("^Installed-.*__iDRAC."),
				KnownFirmware:            []preingestion.FirmwareEntry{version("6.0", false), version("7.10", true), version("7.20", true)},
			},
			explorermodel.FirmwareUefi: {KnownFirmware: []preingestion.FirmwareEntry{version("1.13.2", true)}},
			explorermodel.FirmwareNic:  {KnownFirmware: []preingestion.FirmwareEntry{version("22.0", false)}},
		},
	}}, nil)
	s := New(shared.db, cfg)

	resp, err := s.ListHostFirmware(context.Background(), &pb.ListHostFirmwareRequest{})
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		typ, regex, version string
	}
	var got []row
	for _, f := range resp.Available {
		if f.Model != model {
			continue
		}
		if f.Vendor != "dell" || !f.NeedsExplicitStart {
			t.Fatalf("entry = %v", f)
		}
		got = append(got, row{f.Type, f.InventoryNameRegex, f.Version})
	}
	want := []row{
		{"BMC", "^Installed-.*__iDRAC.", "7.10"},
		{"BMC", "^Installed-.*__iDRAC.", "7.20"},
		{"UEFI", "UNSPECIFIED", "1.13.2"},
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d = %v, want %v", i, got[i], want[i])
		}
	}

	// No firmware models configured: an empty catalog, unless the database
	// holds overrides.
	cfg.Firmware = nil
	resp, err = New(shared.db, cfg).ListHostFirmware(context.Background(), &pb.ListHostFirmwareRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range resp.Available {
		if f.Model == model {
			t.Fatalf("the configured model is listed without a config: %v", f)
		}
	}
}
