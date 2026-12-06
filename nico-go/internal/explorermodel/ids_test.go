package explorermodel

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

// parseCase is one row of the Rust `test_*_id_parse_cases` tables
// (crates/uuid/src/{machine,switch,power_shelf}/mod.rs). want == "" means the
// parse fails with kind.
type parseCase struct {
	name, in, want string
	kind           IDParseErrorKind
}

func runParseCases(t *testing.T, cases []parseCase, parse func(string) (string, error)) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parse(c.in)
			if c.want != "" {
				if err != nil || got != c.want {
					t.Fatalf("got %q (%v), want %q", got, err, c.want)
				}
				return
			}
			var perr *IDParseError
			if !errors.As(err, &perr) || perr.Kind != c.kind {
				t.Fatalf("got %q, error %v; want parse error kind %d", got, err, c.kind)
			}
		})
	}
}

func TestMachineIDParseCases(t *testing.T) {
	const valid = "fm100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg"
	runParseCases(t, []parseCase{
		{name: "valid host TPM machine ID", in: valid, want: valid},
		{name: "mixed-case hardware payload is canonicalized", in: "fm100ht038Bg3QsHo433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", want: valid},
		{name: "one character short", in: "fm100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hc", kind: IDParseLength},
		{name: "empty string", in: "", kind: IDParseLength},
		{name: "invalid prefix casing", in: "FM100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid machine type", in: "fm100xt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid source", in: "fm100dx038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid base32 payload", in: "fm100ht038bg3qsho433vkg684heguv28!qaggmrsh2ugn1qk096n2c6hcg", kind: IDParseEncoding},
	}, func(s string) (string, error) {
		id, err := ParseMachineID(s)
		return id.String(), err
	})

	id, err := ParseMachineID(valid)
	if err != nil || id.Source() != MachineIDSourceTpm || id.MachineType() != MachineTypeHost {
		t.Fatalf("accessors: %v %v %v", err, id.Source(), id.MachineType())
	}
	// JSON form is the plain string, and a bad string fails to decode.
	b, err := json.Marshal(id)
	if err != nil || string(b) != `"`+valid+`"` {
		t.Fatalf("json = %s (%v)", b, err)
	}
	var back MachineID
	if err := json.Unmarshal(b, &back); err != nil || back != id {
		t.Fatalf("json round trip: %v", err)
	}
	if err := json.Unmarshal([]byte(`"fm100xt038"`), &back); err == nil {
		t.Fatal("invalid id must not decode")
	}
}

func TestSwitchAndPowerShelfIDParseCases(t *testing.T) {
	const validSwitch = "sw100nt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg"
	runParseCases(t, []parseCase{
		{name: "valid NVLink TPM switch ID", in: validSwitch, want: validSwitch},
		{name: "one character short", in: "sw100nt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hc", kind: IDParseLength},
		{name: "empty string", in: "", kind: IDParseLength},
		{name: "invalid prefix casing", in: "SW100nt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid switch type", in: "sw100xt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid source", in: "sw100nx038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid base32 payload", in: "sw100nt038bg3qsho433vkg684heguv28!qaggmrsh2ugn1qk096n2c6hcg", kind: IDParseEncoding},
	}, func(s string) (string, error) {
		id, err := ParseSwitchID(s)
		return id.String(), err
	})

	const validShelf = "ps100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg"
	runParseCases(t, []parseCase{
		{name: "valid host TPM power shelf ID", in: validShelf, want: validShelf},
		{name: "one character short", in: "ps100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hc", kind: IDParseLength},
		{name: "empty string", in: "", kind: IDParseLength},
		{name: "invalid prefix casing", in: "PS100ht038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid power shelf type", in: "ps100xt038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid source", in: "ps100dx038bg3qsho433vkg684heguv282qaggmrsh2ugn1qk096n2c6hcg", kind: IDParsePrefix},
		{name: "invalid base32 payload", in: "ps100ht038bg3qsho433vkg684heguv28!qaggmrsh2ugn1qk096n2c6hcg", kind: IDParseEncoding},
	}, func(s string) (string, error) {
		id, err := ParsePowerShelfID(s)
		return id.String(), err
	})
}

// Rust `test_machine_type_mappings`, `test_machine_type_from_id_char`,
// `test_machine_id_source_from_id_char`.
func TestMachineTypeMappings(t *testing.T) {
	rows := []struct {
		ty                       MachineType
		char                     byte
		prefix, metrics, display string
		dpu, host, predicted     bool
	}{
		{MachineTypeDpu, 'd', "fm100d", "dpu", "DPU", true, false, false},
		{MachineTypeHost, 'h', "fm100h", "host", "Host", false, true, false},
		{MachineTypePredictedHost, 'p', "fm100p", "predictedhost", "Host (Predicted)", false, false, true},
	}
	for _, r := range rows {
		if r.ty.IDChar() != r.char || r.ty.IDPrefix() != r.prefix || r.ty.MetricsValue() != r.metrics || r.ty.String() != r.display ||
			r.ty.IsDpu() != r.dpu || r.ty.IsHost() != r.host || r.ty.IsPredictedHost() != r.predicted {
			t.Fatalf("mapping for %v", r.ty)
		}
		if got, ok := MachineTypeFromIDChar(r.char); !ok || got != r.ty {
			t.Fatalf("from id char %c", r.char)
		}
	}
	if _, ok := MachineTypeFromIDChar('x'); ok {
		t.Fatal("unknown type char")
	}
	if MachineIDSourceTpm.IDChar() != 't' || MachineIDSourceProductBoardChassisSerial.IDChar() != 's' {
		t.Fatal("source chars")
	}
}

// The hardware payload is base32-DNSSEC (0-9a-v), lowercase, unpadded, of the
// 32-byte hash. Expected strings are computed by hand for the two trivial
// hashes: 256 zero bits are 52 '0'; 256 one bits are 51 'v' and a final group
// of one data bit (10000 = 'g').
func TestMachineIDEncoding(t *testing.T) {
	var zeros, ones [32]byte
	for i := range ones {
		ones[i] = 0xff
	}
	if got := NewMachineID(MachineIDSourceTpm, zeros, MachineTypeDpu).String(); got != "fm100dt"+strings.Repeat("0", 52) {
		t.Fatalf("zeros = %s", got)
	}
	if got := NewMachineID(MachineIDSourceProductBoardChassisSerial, ones, MachineTypePredictedHost).String(); got != "fm100ps"+strings.Repeat("v", 51)+"g" {
		t.Fatalf("ones = %s", got)
	}
	// A payload whose unused trailing bits are set is rejected, as by
	// data-encoding.
	if _, err := ParseMachineID("fm100ps" + strings.Repeat("v", 52)); err == nil {
		t.Fatal("non-canonical trailing bits must fail")
	}
	// Rust `test_machine_id_order_matches_string_order`.
	var ids []MachineID
	for _, ty := range []MachineType{MachineTypeDpu, MachineTypeHost, MachineTypePredictedHost} {
		for _, src := range []MachineIDSource{MachineIDSourceTpm, MachineIDSourceProductBoardChassisSerial} {
			for _, fill := range []byte{0, 0x55, 0xff} {
				var h [32]byte
				for i := range h {
					h[i] = fill
				}
				ids = append(ids, NewMachineID(src, h, ty))
			}
		}
	}
	for _, l := range ids {
		for _, r := range ids {
			if l.Compare(r) != strings.Compare(l.String(), r.String()) {
				t.Fatalf("order differs for %s and %s", l, r)
			}
		}
	}
}

func loadHardwareInfo(t *testing.T, name string) *HardwareInfo {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var info HardwareInfo
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return &info
}

var dnsNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Rust `derive_machine_id` (api-model machine_id.rs), on the same fixtures.
func TestDeriveMachineIDFromFixtures(t *testing.T) {
	cases := []struct {
		name, fixture string
		ty            MachineType
		constructor   func(*HardwareInfo) (MachineID, error)
	}{
		{"host machine id from x86 fingerprint", "x86_info.json", MachineTypeHost, MachineIDFromHardwareInfo},
		{"dpu machine id from dpu fingerprint", "dpu_info.json", MachineTypeDpu, MachineIDFromHardwareInfo},
		{"predicted-host machine id from dpu fingerprint", "dpu_info.json", MachineTypePredictedHost, HostIDFromDpuHardwareInfo},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			info := loadHardwareInfo(t, c.fixture)
			validate := func(source MachineIDSource) {
				t.Helper()
				id, err := c.constructor(info)
				if err != nil {
					t.Fatal(err)
				}
				s := id.String()
				if !dnsNameRE.MatchString(s) || len(s) != MachineIDLength || !strings.HasPrefix(s, c.ty.IDPrefix()+string(source.IDChar())) {
					t.Fatalf("id %q", s)
				}
				parsed, err := ParseMachineID(s)
				if err != nil || parsed != id || parsed.Source() != source || parsed.MachineType() != c.ty {
					t.Fatalf("parse %q: %v", s, err)
				}
			}
			info.TpmEkCertificate = []byte{1, 2, 3, 4}
			validate(MachineIDSourceTpm)
			info.TpmEkCertificate = nil
			validate(MachineIDSourceProductBoardChassisSerial)
			info.DmiData.ProductSerial = ""
			validate(MachineIDSourceProductBoardChassisSerial)
			info.DmiData.BoardSerial = ""
			validate(MachineIDSourceProductBoardChassisSerial)
			info.DmiData.ChassisSerial = ""
			if _, err := c.constructor(info); err == nil {
				t.Fatal("no serial left: must fail")
			}
		})
	}
	if _, err := HostIDFromDpuHardwareInfo(loadHardwareInfo(t, "x86_info.json")); err == nil {
		t.Fatal("host id from a non-DPU fingerprint must fail (Rust panics)")
	}
}

func infoForID(tpm []byte, serials *[3]string) *HardwareInfo {
	info := &HardwareInfo{TpmEkCertificate: tpm}
	if serials != nil {
		info.DmiData = &DmiData{ProductSerial: serials[0], BoardSerial: serials[1], ChassisSerial: serials[2]}
	}
	return info
}

// Rust `from_hardware_info_with_type_*` tables.
func TestMachineIDFromHardwareInfoWithType(t *testing.T) {
	all := &[3]string{"p1", "b1", "c1"}
	errorCases := []struct {
		name string
		info *HardwareInfo
		kind MissingHardwareInfoKind
		ok   bool
	}{
		{"present but empty TPM cert is rejected", infoForID([]byte{}, nil), MissingTPMCertEmpty, false},
		{"empty TPM cert is rejected even with valid serials present", infoForID([]byte{}, all), MissingTPMCertEmpty, false},
		{"DMI data with all serials blank is rejected", infoForID(nil, &[3]string{}), MissingSerial, false},
		{"neither TPM nor DMI present", infoForID(nil, nil), MissingAll, false},
		{"non-empty TPM cert derives an ID", infoForID([]byte{1, 2, 3, 4}, nil), 0, true},
		{"product serial alone derives an ID", infoForID(nil, &[3]string{"p1", "", ""}), 0, true},
		{"board serial alone derives an ID", infoForID(nil, &[3]string{"", "b1", ""}), 0, true},
		{"chassis serial alone derives an ID", infoForID(nil, &[3]string{"", "", "c1"}), 0, true},
		{"all three serials present derives an ID", infoForID(nil, all), 0, true},
	}
	for _, c := range errorCases {
		t.Run(c.name, func(t *testing.T) {
			id, err := MachineIDFromHardwareInfoWithType(c.info, MachineTypeHost)
			if c.ok {
				if err != nil || len(id.String()) != MachineIDLength {
					t.Fatalf("id %q err %v", id, err)
				}
				return
			}
			var missing *MissingHardwareInfoError
			if !errors.As(err, &missing) || missing.Kind != c.kind {
				t.Fatalf("err = %v", err)
			}
		})
	}

	prefixCases := []struct {
		info   *HardwareInfo
		ty     MachineType
		prefix string
		source MachineIDSource
	}{
		{infoForID([]byte{1}, nil), MachineTypeHost, "fm100ht", MachineIDSourceTpm},
		{infoForID([]byte{1}, nil), MachineTypeDpu, "fm100dt", MachineIDSourceTpm},
		{infoForID([]byte{9}, all), MachineTypeHost, "fm100ht", MachineIDSourceTpm},
		{infoForID(nil, all), MachineTypePredictedHost, "fm100ps", MachineIDSourceProductBoardChassisSerial},
		{infoForID(nil, all), MachineTypeHost, "fm100hs", MachineIDSourceProductBoardChassisSerial},
		{infoForID(nil, all), MachineTypeDpu, "fm100ds", MachineIDSourceProductBoardChassisSerial},
	}
	for _, c := range prefixCases {
		id, err := MachineIDFromHardwareInfoWithType(c.info, c.ty)
		if err != nil || !strings.HasPrefix(id.String(), c.prefix) || id.Source() != c.source || id.MachineType() != c.ty {
			t.Fatalf("%s: %q %v", c.prefix, id, err)
		}
	}

	derive := func(info *HardwareInfo) MachineID {
		id, err := MachineIDFromHardwareInfoWithType(info, MachineTypeHost)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if derive(infoForID([]byte{1, 2, 3}, nil)) != derive(infoForID([]byte{1, 2, 3}, nil)) ||
		derive(infoForID([]byte{1, 2, 3}, nil)) == derive(infoForID([]byte{4, 5, 6}, nil)) ||
		derive(infoForID(nil, all)) == derive(infoForID(nil, &[3]string{"p2", "b1", "c1"})) ||
		derive(infoForID(nil, all)) != derive(infoForID(nil, all)) {
		t.Fatal("derivation must be a deterministic function of the fingerprint")
	}
}

// Rust `generate_machine_id_for_dpu`: the one fixed input/output pair for the
// hash in the Rust tree, checked through both derivation paths.
func TestGenerateMachineIDForDpu(t *testing.T) {
	const want = "fm100dsbiu5ckus880v8407u0mkcensa39cule26im5gnpvmuufckacguc0"
	vendor := BMCVendorNvidia
	mode := BlueFieldModeDpu
	base, err := ParseBaseMac("A088C208804C")
	if err != nil {
		t.Fatal(err)
	}
	report := EndpointExplorationReport{
		EndpointType: EndpointTypeBmc,
		Vendor:       &vendor,
		Managers:     []Manager{{ID: "bmc"}},
		Systems: []ComputerSystem{{
			ID: "Bluefield", SerialNumber: sp("MT2242XZ00NX"),
			Attributes: ComputerSystemAttributes{NicMode: &mode}, BaseMac: &base,
		}},
		Chassis: []Chassis{{ID: "NIC.Slot.1", SerialNumber: sp("MT2242XZ00NX")}},
		Service: []Service{{ID: "FirmwareInventory"}, {ID: "SoftwareInventory"}},
	}
	id, err := report.GenerateMachineID(false)
	if err != nil || id == nil || report.MachineID == nil {
		t.Fatalf("generate: %v %v", id, err)
	}
	if id.String() != want || report.MachineID.String() != want {
		t.Fatalf("id = %s", id)
	}
	// Equal to what is generated in band from the DPU's hardware info.
	inband, err := MachineIDFromHardwareInfo(loadHardwareInfo(t, "dpu_info.json"))
	if err != nil || inband != *id {
		t.Fatalf("in-band id = %s (%v)", inband, err)
	}
	serialized := mustMarshal(t, report)
	if !strings.Contains(serialized, `"MachineId":"`+want+`"`) {
		t.Fatalf("serialized = %s", serialized)
	}
	var back EndpointExplorationReport
	if err := json.Unmarshal([]byte(serialized), &back); err != nil || back.MachineID == nil || *back.MachineID != *id {
		t.Fatalf("round trip: %v", err)
	}

	// A non-DPU endpoint gets an id only when forced, and then a predicted
	// host id.
	host := EndpointExplorationReport{Systems: []ComputerSystem{{ID: "System.Embedded.1", SerialNumber: sp("HOST1")}}}
	if id, err := host.GenerateMachineID(false); err != nil || id != nil || host.MachineID != nil {
		t.Fatalf("host without force: %v %v", id, err)
	}
	if id, err := host.GenerateMachineID(true); err != nil || id == nil || id.MachineType() != MachineTypePredictedHost {
		t.Fatalf("host with force: %v %v", id, err)
	}
}
