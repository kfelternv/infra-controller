package preingestion

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

func TestBfbCopyManagerResolveOrTimeout(t *testing.T) {
	addr := netip.MustParseAddr("10.0.0.1")
	type step struct {
		name     string
		setup    func(*bfbCopyManager)
		timedOut bool
		want     bfbResolution
		result   bfbCopyResult
		// tracked is whether the address is still tracked afterwards.
		tracked bool
	}
	steps := []step{
		{name: "untracked inside the deadline is an orphan", want: bfbUntracked},
		{name: "untracked past the deadline timed out", timedOut: true, want: bfbTimedOut},
		{name: "tracked without a result is pending", setup: func(b *bfbCopyManager) { b.started(addr) }, want: bfbPending, tracked: true},
		{name: "tracked without a result past the deadline timed out",
			setup: func(b *bfbCopyManager) { b.started(addr) }, timedOut: true, want: bfbTimedOut},
		{name: "a result is taken",
			setup: func(b *bfbCopyManager) { b.started(addr); b.completed(addr, bfbCopyResult{success: true}) },
			want:  bfbReady, result: bfbCopyResult{success: true}},
		{name: "a result wins over the deadline",
			setup:    func(b *bfbCopyManager) { b.started(addr); b.completed(addr, bfbCopyResult{failure: "boom"}) },
			timedOut: true, want: bfbReady, result: bfbCopyResult{failure: "boom"}},
		{name: "a cleared copy is untracked",
			setup: func(b *bfbCopyManager) { b.started(addr); b.clear(addr) }, want: bfbUntracked},
	}
	for _, s := range steps {
		b := &bfbCopyManager{active: map[netip.Addr]*bfbCopyResult{}}
		if s.setup != nil {
			s.setup(b)
		}
		got, result := b.resolveOrTimeout(addr, s.timedOut)
		_, tracked := b.active[addr]
		if got != s.want || result != s.result || tracked != s.tracked {
			t.Errorf("%s: resolution %v result %+v tracked %v, want %v %+v %v", s.name, got, result, tracked, s.want, s.result, s.tracked)
		}
	}

	// A copy that finishes after the poll loop gave up is not recorded.
	b := &bfbCopyManager{active: map[netip.Addr]*bfbCopyResult{}}
	if b.completed(addr, bfbCopyResult{success: true}) {
		t.Error("completed reported an untracked copy as recorded")
	}
	if _, tracked := b.active[addr]; tracked {
		t.Error("completed started tracking an untracked copy")
	}
}

func TestRustDebugOptMac(t *testing.T) {
	mac, err := nettype.ParseMAC("00:1a:ff:10:02:03")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rustDebugOptMac(&mac), "Some(MacAddress { bytes: [0, 26, 255, 16, 2, 3] })"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := rustDebugOptMac(nil); got != "None" {
		t.Errorf("nil: %q", got)
	}
}

func TestRustDebugString(t *testing.T) {
	for in, want := range map[string]string{
		"plain":       `"plain"`,
		`a "b" \c`:    `"a \"b\" \\c"`,
		"line\nbreak": `"line\nbreak"`,
		"tab\there":   `"tab\there"`,
		"bell\x07":    `"bell\u{7}"`,
	} {
		if got := rustDebugString(in); got != want {
			t.Errorf("%q: got %s, want %s", in, got, want)
		}
	}
}

func TestIsBfbArtifact(t *testing.T) {
	for path, want := range map[string]bool{
		"/fw/bf3.bfb":     true,
		"/fw/BF3.BFB":     true,
		"/fw/bfb":         true,
		"/fw/.bfb":        false,
		"/fw/bfb.bin":     false,
		"/fw/image":       false,
		"/fw/bfb/idrac.d": false,
	} {
		if got := isBfbArtifact(path); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
}

func TestResolvePreingestionFirmwareArtifact(t *testing.T) {
	s := func(v string) *string { return &v }
	cases := []struct {
		name    string
		entry   FirmwareEntry
		pos     uint32
		want    preingestionFirmwareArtifact
		wantErr string
	}{
		{name: "legacy filename without url is local",
			entry: FirmwareEntry{Version: "1", Filename: s("/fw/a.bin")},
			want:  preingestionFirmwareArtifact{localPath: "/fw/a.bin", bfbImageURI: "file://dev/null//fw/a.bin"}},
		{name: "legacy filename with url is remote",
			entry: FirmwareEntry{Version: "1", Filename: s("/fw/a.bin"), URL: s(" https://fw.example/a.bin "), Checksum: s("abc")},
			want: preingestionFirmwareArtifact{localPath: "/fw/a.bin", remote: true, url: "https://fw.example/a.bin", sha256: "abc",
				bfbImageURI: " https://fw.example/a.bin //fw/a.bin"}},
		{name: "legacy filenames are indexed",
			entry: FirmwareEntry{Version: "1", Filenames: []string{"/fw/a.bin", "/fw/b.bin"}}, pos: 1,
			want: preingestionFirmwareArtifact{localPath: "/fw/b.bin", bfbImageURI: "file://dev/null//fw/b.bin"}},
		{name: "files[] url resolves into the cache directory",
			entry: FirmwareEntry{Version: "1", Files: []FirmwareFileArtifact{{URL: s("https://fw.example/dir/a.bin"), SHA256: "abc"}}},
			want: preingestionFirmwareArtifact{
				// localPath is filled in below: {cache}/{sha256 of the url}/a.bin.
				remote: true, url: "https://fw.example/dir/a.bin", sha256: "abc", bfbImageURI: "https://fw.example/dir/a.bin"}},
		{name: "files[] filename is local",
			entry: FirmwareEntry{Version: "1", URL: s("http://pxe"), Files: []FirmwareFileArtifact{{Filename: s("/fw/a.bfb")}}},
			want:  preingestionFirmwareArtifact{localPath: "/fw/a.bfb", bfbImageURI: "http://pxe//fw/a.bfb"}},
		{name: "files[] index out of range",
			entry: FirmwareEntry{Version: "9", Files: []FirmwareFileArtifact{{Filename: s("/fw/a.bin")}}}, pos: 1,
			wantErr: "firmware version 9 has no files[] artifact at index 1"},
	}
	for _, c := range cases {
		got, err := resolvePreingestionFirmwareArtifact("/cache", &c.entry, c.pos)
		if c.wantErr != "" {
			if err == nil || err.Error() != c.wantErr {
				t.Errorf("%s: error %v, want %q", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.name == "files[] url resolves into the cache directory" {
			// The directory is the hex SHA-256 of the URL; check its shape and
			// that it is derived from the URL.
			want, ok := firmwareCacheFilename("/cache", "https://fw.example/dir/a.bin")
			if !ok || !regexp.MustCompile(`^/cache/[0-9a-f]{64}/a\.bin$`).MatchString(want) {
				t.Fatalf("cache filename %q", want)
			}
			c.want.localPath = want
		}
		if *got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, *got, c.want)
		}
	}
}

func TestHostFirmwareConfigOverrideMerge(t *testing.T) {
	s := func(v string) *string { return &v }
	base := NewFirmwareConfig("", []*Firmware{{
		Vendor: explorermodel.BMCVendorDell, Model: "PowerEdge R750",
		Ordering: []explorermodel.FirmwareComponentType{explorermodel.FirmwareBmc},
		Components: map[explorermodel.FirmwareComponentType]*FirmwareComponent{
			explorermodel.FirmwareBmc: {
				CurrentVersionReportedAs:  regexp.MustCompile("^idrac$"),
				PreingestUpgradeWhenBelow: s("5.0"),
				KnownFirmware: []FirmwareEntry{
					{Version: "6.0", Default: true, Filename: s("/fw/6.bin")},
					{Version: "5.0", Filename: s("/fw/5.bin")},
				},
			},
		},
	}}, nil)

	var override HostFirmwareConfig
	doc := `{"vendor":"Dell","model":"poweredge r750","ordering":["uefi","bmc"],"explicit_start_needed":true,
	  "components":{
	    "bmc":{"preingest_upgrade_when_below":"6.5","known_firmware":[{"version":"7.0","default":true,"filename":"/fw/7.bin"},{"version":"5.0","filename":"/fw/5b.bin"}]},
	    "uefi":{"current_version_reported_as":"^bios$","known_firmware":[{"version":"1.2","default":true,"filename":"/fw/bios.bin"}]}}}`
	if err := json.Unmarshal([]byte(doc), &override); err != nil {
		t.Fatal(err)
	}

	snapshot := base.CreateSnapshotWithOverrides([]HostFirmwareConfig{override})
	got := snapshot.Find(explorermodel.BMCVendorDell, "PowerEdge R750")
	if got == nil {
		t.Fatal("no firmware after the merge")
	}
	if !got.ExplicitStartNeeded || len(got.Ordering) != 2 || got.Ordering[0] != explorermodel.FirmwareBmc || got.Ordering[1] != explorermodel.FirmwareUefi {
		t.Errorf("explicit start %v ordering %v", got.ExplicitStartNeeded, got.Ordering)
	}
	bmc := got.Components[explorermodel.FirmwareBmc]
	if bmc.CurrentVersionReportedAs.String() != "^idrac$" || *bmc.PreingestUpgradeWhenBelow != "6.5" {
		t.Errorf("bmc component: regex %v minimum %v", bmc.CurrentVersionReportedAs, *bmc.PreingestUpgradeWhenBelow)
	}
	type entry struct {
		version, filename string
		isDefault         bool
	}
	var entries []entry
	for _, e := range bmc.KnownFirmware {
		entries = append(entries, entry{e.Version, *e.Filename, e.Default})
	}
	want := []entry{{"6.0", "/fw/6.bin", false}, {"5.0", "/fw/5b.bin", false}, {"7.0", "/fw/7.bin", true}}
	if len(entries) != len(want) {
		t.Fatalf("bmc known firmware %+v, want %+v", entries, want)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Errorf("bmc known firmware[%d] %+v, want %+v", i, entries[i], want[i])
		}
	}
	if uefi := got.Components[explorermodel.FirmwareUefi]; uefi == nil || uefi.CurrentVersionReportedAs.String() != "^bios$" {
		t.Errorf("uefi component: %+v", uefi)
	}

	// The configuration itself is not changed by a snapshot's overrides.
	if again := base.CreateSnapshot().Find(explorermodel.BMCVendorDell, "PowerEdge R750"); len(again.Components) != 1 ||
		*again.Components[explorermodel.FirmwareBmc].PreingestUpgradeWhenBelow != "5.0" ||
		len(again.Components[explorermodel.FirmwareBmc].KnownFirmware) != 2 {
		t.Errorf("the base configuration changed: %+v", again.Components[explorermodel.FirmwareBmc])
	}
}

func TestFirmwareEntryRejectsUnknownFields(t *testing.T) {
	var entry FirmwareEntry
	if err := json.Unmarshal([]byte(`{"version":"1","defualt":true}`), &entry); err == nil {
		t.Error("an unknown field was accepted")
	}
	if err := json.Unmarshal([]byte(`{"version":"1","files":[{"sha256":"abc"}]}`), &entry); err == nil {
		t.Error("a files[] artifact with no filename or url was accepted")
	}
}

func TestNeedUpgrade(t *testing.T) {
	s := func(v string) *string { return &v }
	fw := &Firmware{Components: map[explorermodel.FirmwareComponentType]*FirmwareComponent{
		explorermodel.FirmwareBmc: {
			CurrentVersionReportedAs: regexp.MustCompile("^bmc$"),
			KnownFirmware:            []FirmwareEntry{{Version: "1.0"}, {Version: "2.0", Default: true}},
		},
	}}
	endpoint := func(version *string) *explorermodel.ExploredEndpoint {
		return &explorermodel.ExploredEndpoint{Report: explorermodel.EndpointExplorationReport{
			Service: []explorermodel.Service{{ID: "FirmwareInventory", Inventories: []explorermodel.Inventory{{ID: "bmc", Version: version}}}},
		}}
	}
	if got := needUpgrade(endpoint(s("1.0")), fw, explorermodel.FirmwareBmc); got == nil || got.Version != "2.0" {
		t.Errorf("at 1.0: %+v, want the 2.0 entry", got)
	}
	if got := needUpgrade(endpoint(s("2.0")), fw, explorermodel.FirmwareBmc); got != nil {
		t.Errorf("at the desired version: %+v", got)
	}
	if got := needUpgrade(endpoint(nil), fw, explorermodel.FirmwareBmc); got != nil {
		t.Errorf("with no reported version: %+v", got)
	}
	if got := needUpgrade(endpoint(s("1.0")), fw, explorermodel.FirmwareUefi); got != nil {
		t.Errorf("for an unconfigured component: %+v", got)
	}
}
