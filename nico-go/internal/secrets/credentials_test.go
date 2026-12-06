package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

var testMAC = nettype.MAC{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

// The expected strings are the literals of `CredentialKey::to_key_str` in
// crates/secrets/src/credentials.rs, including the ones its tests pin.
func TestToKeyStrPaths(t *testing.T) {
	opID := [16]byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0xff}
	cases := []struct {
		name   string
		key    CredentialKey
		want   string
		prefix CredentialPrefix
	}{
		{"dpu ssh", DpuSsh{MachineID: "fm100dsasb5dsh6e6ogogslpovne4rj82rp9jlf00qd7mcvmaadv85phk3g"}, "machines/fm100dsasb5dsh6e6ogogslpovne4rj82rp9jlf00qd7mcvmaadv85phk3g/dpu-ssh", PrefixDpuSsh},
		{"dpu hbn", DpuHbn{MachineID: "fm100dsasb5dsh6e6ogogslpovne4rj82rp9jlf00qd7mcvmaadv85phk3g"}, "machines/fm100dsasb5dsh6e6ogogslpovne4rj82rp9jlf00qd7mcvmaadv85phk3g/dpu-hbn", PrefixDpuHbn},
		{"dpu redfish unknown", DpuRedfish{DpuHardwareDefault(DpuModelUnknown)}, "machines/all_dpus/factory_default/bmc-metadata-items/root", PrefixDpuRedfish},
		{"dpu redfish bf2", DpuRedfish{DpuHardwareDefault(DpuModelBlueField2)}, "machines/all_dpus/factory_default/bmc-metadata-items/bf2", PrefixDpuRedfish},
		{"dpu redfish bf3", DpuRedfish{DpuHardwareDefault(DpuModelBlueField3)}, "machines/all_dpus/factory_default/bmc-metadata-items/bf3", PrefixDpuRedfish},
		{"dpu redfish bf4", DpuRedfish{DpuHardwareDefault(DpuModelBlueField4)}, "machines/all_dpus/factory_default/bmc-metadata-items/bf4", PrefixDpuRedfish},
		{"dpu redfish site", DpuRedfish{SiteDefault()}, "machines/all_dpus/site_default/bmc-metadata-items/root", PrefixDpuRedfish},
		{"host redfish nvidia", HostRedfish{HostHardwareDefault(BMCVendorNvidia)}, "machines/all_hosts/factory_default/bmc-metadata-items/nvidia", PrefixHostRedfish},
		{"host redfish lenovoami", HostRedfish{HostHardwareDefault(BMCVendorLenovoAMI)}, "machines/all_hosts/factory_default/bmc-metadata-items/lenovoami", PrefixHostRedfish},
		{"host redfish unknown", HostRedfish{HostHardwareDefault(BMCVendorUnknown)}, "machines/all_hosts/factory_default/bmc-metadata-items/unknown", PrefixHostRedfish},
		{"host redfish site", HostRedfish{SiteDefault()}, "machines/all_hosts/site_default/bmc-metadata-items/root", PrefixHostRedfish},
		{"ufm", UfmAuth{Fabric: "test-fabric"}, "ufm/test-fabric/auth", PrefixUfmAuth},
		{"dpu uefi factory", DpuUefi{DpuHardwareDefault(DpuModelUnknown)}, "machines/all_dpus/factory_default/uefi-metadata-items/auth", PrefixDpuUefi},
		{"dpu uefi site", DpuUefi{SiteDefault()}, "machines/all_dpus/site_default/uefi-metadata-items/auth", PrefixDpuUefi},
		{"host uefi site", HostUefi{SiteDefault()}, "machines/all_hosts/site_default/uefi-metadata-items/auth", PrefixHostUefi},
		{"bmc site root", BmcCredentials{SiteWideRoot{}}, "machines/bmc/site/root", PrefixBmcCredentials},
		{"bmc site root v3", BmcCredentials{SiteWideRootVersioned{Version: 3}}, "machines/bmc/site/root/v3", PrefixBmcCredentials},
		{"bmc root", BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}, "machines/bmc/AA:BB:CC:DD:EE:FF/root", PrefixBmcCredentials},
		{"dpf previous", BmcCredentials{DpfBmcRotation{OperationID: opID, Candidate: DpfBmcRotationPrevious}}, "machines/bmc/dpf-rotation/000102030405060708090a0b0c0d0eff/previous", PrefixBmcCredentials},
		{"dpf target", BmcCredentials{DpfBmcRotation{OperationID: opID, Candidate: DpfBmcRotationTarget}}, "machines/bmc/dpf-rotation/000102030405060708090a0b0c0d0eff/target", PrefixBmcCredentials},
		{"bmc forge admin", BmcCredentials{BmcForgeAdmin{BmcMacAddress: testMAC}}, "machines/bmc/AA:BB:CC:DD:EE:FF/forge-admin-account", PrefixBmcCredentials},
		{"dpu service", BmcCredentials{SiteWideDpuBmcService{}}, "machines/bmc/site/dpu_service", PrefixBmcCredentials},
		{"dpu service v2", BmcCredentials{SiteWideDpuBmcServiceVersioned{Version: 2}}, "machines/bmc/site/dpu_service/v2", PrefixBmcCredentials},
		{"lockdown v0", NicLockdownIkm{NicLockdownIkmSiteWide{Version: 0}}, "machines/nic_lockdown_ikm/site/root/v0", PrefixNicLockdownIkm},
		{"lockdown v12", NicLockdownIkm{NicLockdownIkmSiteWide{Version: 12}}, "machines/nic_lockdown_ikm/site/root/v12", PrefixNicLockdownIkm},
		{"host uefi v0", HostUefiSiteVersioned{Version: 0}, "machines/all_hosts/site_default/uefi-metadata-items/auth/v0", PrefixHostUefi},
		{"dpu uefi v7", DpuUefiSiteVersioned{Version: 7}, "machines/all_dpus/site_default/uefi-metadata-items/auth/v7", PrefixDpuUefi},
		{"extension service", ExtensionService{ServiceID: "svc1", Version: "v1"}, "machines/extension-services/svc1/versions/v1/credential", PrefixExtensionService},
		{"nmxm", NmxM{NmxmID: "nmxm1"}, "nmxm/nmxm1/auth", PrefixNmxM},
		{"nvos admin", SwitchNvosAdmin{BmcMacAddress: testMAC}, "switch_nvos/AA:BB:CC:DD:EE:FF/admin", PrefixSwitchNvosAdmin},
		{"nvos site admin", SwitchNvosSiteAdminForVersion(2), "switch_nvos/site/admin/v2", PrefixSwitchNvosAdmin},
		{"mqtt dpa", MqttAuth{MqttDpa}, "mqtt/dpa/auth", PrefixMqttAuth},
		{"mqtt event bus", MqttAuth{MqttDsxExchangeEventBus}, "mqtt/dsx-exchange-event-bus/auth", PrefixMqttAuth},
		{"mqtt consumer", MqttAuth{MqttDsxExchangeConsumer}, "mqtt/dsx-exchange-consumer/auth", PrefixMqttAuth},
		{"machine identity", MachineIdentityEncryptionKey{KeyID: "kv1"}, "machine_identity/encryption_keys/kv1", PrefixMachineIdentityEncryptionKey},
		{"bgp", Bgp{BgpSiteWideLeafPassword}, "bgp/leaf/site/auth", PrefixBgp},
		{"rack", RackMaintenanceAccessToken{RackID: "rack-01"}, "racks/rack-01/maintenance/access-token", PrefixRackMaintenanceAccessToken},
		{"firmware artifact", FirmwareArtifactAccessToken{Name: "../repo/name"}, "firmware_artifacts/Li4vcmVwby9uYW1l/access-token", PrefixFirmwareArtifactAccessToken},
		{"container registry", ContainerRegistry{Registry: "nvcr.io"}, "container_registries/nvcr.io/auth", PrefixContainerRegistry},
	}
	for _, c := range cases {
		got := c.key.ToKeyStr()
		if got != c.want {
			t.Errorf("%s: ToKeyStr = %q, want %q", c.name, got, c.want)
		}
		if c.key.Prefix() != c.prefix {
			t.Errorf("%s: Prefix = %v, want %v", c.name, c.key.Prefix(), c.prefix)
		}
		// Rust tests to_key_str_produces_valid_paths / to_key_str_matches_prefix.
		if got == "" || strings.HasPrefix(got, "/") || strings.HasSuffix(got, "/") || !strings.HasPrefix(got, c.key.Prefix().AsStr()) {
			t.Errorf("%s: path %q is not well formed for prefix %q", c.name, got, c.key.Prefix().AsStr())
		}
	}
}

func TestVersionResolvers(t *testing.T) {
	if got := (BmcCredentials{SiteWideRootForVersion(0)}).ToKeyStr(); got != "machines/bmc/site/root" {
		t.Errorf("site_wide_root(0) = %q", got)
	}
	if got := (BmcCredentials{SiteWideRootForVersion(4)}).ToKeyStr(); got != "machines/bmc/site/root/v4" {
		t.Errorf("site_wide_root(4) = %q", got)
	}
	if got := (BmcCredentials{SiteWideDpuBmcServiceForVersion(0)}).ToKeyStr(); got != "machines/bmc/site/dpu_service" {
		t.Errorf("site_wide_dpu_bmc_service(0) = %q", got)
	}
	if got := (BmcCredentials{SiteWideDpuBmcServiceForVersion(1)}).ToKeyStr(); got != "machines/bmc/site/dpu_service/v1" {
		t.Errorf("site_wide_dpu_bmc_service(1) = %q", got)
	}
	if got := HostUefiSiteDefault(0).ToKeyStr(); got != "machines/all_hosts/site_default/uefi-metadata-items/auth" {
		t.Errorf("host_uefi_site_default(0) = %q", got)
	}
	if got := HostUefiSiteDefault(2).ToKeyStr(); got != "machines/all_hosts/site_default/uefi-metadata-items/auth/v2" {
		t.Errorf("host_uefi_site_default(2) = %q", got)
	}
	if got := DpuUefiSiteDefault(0).ToKeyStr(); got != "machines/all_dpus/site_default/uefi-metadata-items/auth" {
		t.Errorf("dpu_uefi_site_default(0) = %q", got)
	}
	if got := DpuUefiSiteDefault(2).ToKeyStr(); got != "machines/all_dpus/site_default/uefi-metadata-items/auth/v2" {
		t.Errorf("dpu_uefi_site_default(2) = %q", got)
	}
	required := RequiredSiteDefaultCredentialKeys()
	want := []string{
		"machines/bmc/site/root",
		"machines/all_dpus/site_default/uefi-metadata-items/auth",
		"machines/all_hosts/site_default/uefi-metadata-items/auth",
	}
	for i, k := range required {
		if k.ToKeyStr() != want[i] {
			t.Errorf("required key %d = %q, want %q", i, k.ToKeyStr(), want[i])
		}
	}
}

func TestToKeyStrPanicsOnInvalidCombination(t *testing.T) {
	for name, key := range map[string]CredentialKey{
		"dpu redfish host default": DpuRedfish{HostHardwareDefault(BMCVendorDell)},
		"host redfish dpu default": HostRedfish{DpuHardwareDefault(DpuModelUnknown)},
		"dpu uefi host default":    DpuUefi{HostHardwareDefault(BMCVendorDell)},
		"host uefi dpu default":    HostUefi{DpuHardwareDefault(DpuModelUnknown)},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: ToKeyStr did not panic", name)
				}
			}()
			_ = key.ToKeyStr()
		}()
	}
}

func TestPrefixAllIsComplete(t *testing.T) {
	if n := len(AllCredentialPrefixes()); n != 18 {
		t.Fatalf("AllCredentialPrefixes has %d entries, want 18", n)
	}
	for _, p := range AllCredentialPrefixes() {
		if p.AsStr() == "" {
			t.Errorf("prefix %d has an empty string", p)
		}
	}
}

// serde_json output for the Rust enum, including its string escaping, which
// differs from encoding/json (no HTML escaping, \b and \f short forms).
func TestCredentialsJSON(t *testing.T) {
	cases := []struct {
		creds Credentials
		want  string
	}{
		{NewCredentials("root", "pass"), `{"UsernamePassword":{"username":"root","password":"pass"}}`},
		{NewCredentials("a\"b\\c", "<&> \x7f"), "{\"UsernamePassword\":{\"username\":\"a\\\"b\\\\c\",\"password\":\"<&> \x7f\"}}"},
		{NewCredentials("\x00\x08\t\n\x0c\r\x1f", "é"), `{"UsernamePassword":{"username":"\u0000\b\t\n\f\r\u001f","password":"é"}}`},
		{NewCredentials("", ""), `{"UsernamePassword":{"username":"","password":""}}`},
	}
	for _, c := range cases {
		got := c.creds.SerdeJSON()
		if string(got) != c.want {
			t.Errorf("Marshal = %s, want %s", got, c.want)
		}
		viaMarshal, err := json.Marshal(c.creds)
		if err != nil {
			t.Fatal(err)
		}
		var back Credentials
		if err := json.Unmarshal(viaMarshal, &back); err != nil || back != c.creds {
			t.Errorf("json.Marshal round trip = %#v %v", back, err)
		}
		if err := json.Unmarshal(got, &back); err != nil {
			t.Fatalf("Unmarshal(%s): %v", got, err)
		}
		if back != c.creds {
			t.Errorf("round trip = %#v, want %#v", back, c.creds)
		}
	}

	var c Credentials
	if err := json.Unmarshal([]byte(`{"UsernamePassword":{"password":"p","extra":1,"username":"u"}}`), &c); err != nil || c != NewCredentials("u", "p") {
		t.Errorf("unknown fields: %v %#v", err, c)
	}
	if err := json.Unmarshal([]byte(`{"UsernamePassword":["u","p"]}`), &c); err != nil || c != NewCredentials("u", "p") {
		t.Errorf("sequence form: %v %#v", err, c)
	}
	for _, bad := range []string{
		`{"UsernamePassword":{"username":"u"}}`,
		`{"UsernamePassword":{"username":"u","password":null}}`,
		`{"UsernamePassword":{"username":1,"password":"p"}}`,
		`{"Other":{"username":"u","password":"p"}}`,
		`{"username":"u","password":"p"}`,
		`"UsernamePassword"`,
		`{}`,
	} {
		if err := json.Unmarshal([]byte(bad), &c); err == nil {
			t.Errorf("Unmarshal(%s) succeeded", bad)
		}
	}
}

func TestCredentialsStringRedactsPassword(t *testing.T) {
	c := NewCredentials("root", "hunter2")
	for _, s := range []string{c.String(), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), fmt.Sprintf("%s", &c)} {
		if strings.Contains(s, "hunter2") {
			t.Errorf("password leaked in %q", s)
		}
	}
	if want := `UsernamePassword { username: "root", password: "REDACTED" }`; c.String() != want {
		t.Errorf("String = %q, want %q", c.String(), want)
	}
}

func TestGeneratedPassword(t *testing.T) {
	for i := 0; i < 256; i++ {
		p := GeneratePassword()
		if len(p) != PasswordLen {
			t.Fatalf("len = %d", len(p))
		}
		if err := ValidatePasswordStrength(p); err != nil {
			t.Fatalf("generated password %q fails the policy: %v", p, err)
		}
		for _, c := range p {
			if !strings.ContainsRune(upperChars+lowerChars+numChars+specialChars, c) {
				t.Fatalf("generated password %q has a character outside the charset", p)
			}
		}
	}
	for i := 0; i < 256; i++ {
		p := GeneratePasswordNoSpecialChar()
		if len(p) != PasswordLen {
			t.Fatalf("len = %d", len(p))
		}
		var upper, lower, digit bool
		for _, c := range p {
			switch {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			default:
				t.Fatalf("no-special password %q has a non-alphanumeric character", p)
			}
		}
		if !upper || !lower || !digit {
			t.Fatalf("no-special password %q misses a class", p)
		}
	}
}

// Rust: validate_password_strength_table and
// validate_password_strength_reports_specific_failures.
func TestValidatePasswordStrength(t *testing.T) {
	cases := []struct {
		name string
		pw   string
		ok   bool
	}{
		{"valid: all four classes, long enough", "Abcdefghijk1234!", true},
		{"too short", "Ab1!", false},
		{"missing uppercase", "abcdefghijk1234!", false},
		{"missing lowercase", "ABCDEFGHIJK1234!", false},
		{"missing digit", "Abcdefghijklmn!@", false},
		{"missing punctuation", "Abcdefghijk12345", false},
	}
	for _, c := range cases {
		if err := ValidatePasswordStrength(c.pw); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	var pe *PasswordPolicyError
	err := ValidatePasswordStrength("Ab1!")
	if !errors.As(err, &pe) || !pe.TooShort || pe.Min != 16 || pe.Actual != 4 {
		t.Errorf("too short error = %#v", err)
	}
	if err.Error() != "password too short: 4 characters, minimum 16" {
		t.Errorf("message = %q", err.Error())
	}
	err = ValidatePasswordStrength("abcdefghijklmnop")
	if err == nil || err.Error() != "password is missing required character classes: uppercase, digit, punctuation" {
		t.Errorf("missing classes error = %v", err)
	}
}

func TestMqttCredentialTypeAcceptsAnyLetterCase(t *testing.T) {
	for name, want := range map[string]MqttCredentialType{
		"DsxExchangeConsumer": MqttDsxExchangeConsumer,
		"dsxexchangeconsumer": MqttDsxExchangeConsumer,
		"DPA":                 MqttDpa,
		"dsxexchangeeventbus": MqttDsxExchangeEventBus,
	} {
		var got MqttCredentialType
		if err := json.Unmarshal([]byte(`"`+name+`"`), &got); err != nil || got != want {
			t.Errorf("%s: %v %q", name, err, got)
		}
	}
	var got MqttCredentialType
	if err := json.Unmarshal([]byte(`"dsx_exchange_consumer"`), &got); err == nil {
		t.Error("dsx_exchange_consumer parsed")
	}
	err := json.Unmarshal([]byte(`"other"`), &got)
	if err == nil || !strings.Contains(err.Error(), "unknown variant `other`, expected one of `Dpa`, `DsxExchangeEventBus`, `DsxExchangeConsumer`") {
		t.Errorf("unknown variant error = %v", err)
	}
	out, _ := json.Marshal(MqttDsxExchangeConsumer)
	if string(out) != `"DsxExchangeConsumer"` {
		t.Errorf("Marshal = %s", out)
	}
}

// fallbackReader answers every key with one credential, like Rust's
// TestCredentialManager::new(fallback).
type fallbackReader struct{ creds Credentials }

func (f fallbackReader) GetCredentials(context.Context, CredentialKey) (*Credentials, error) {
	c := f.creds
	return &c, nil
}

// Rust: composite_manager_delegates_reads_and_writes.
func TestCompositeManagerDelegatesReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	writer := NewMemoryStore()
	composite := NewCompositeCredentialManager(fallbackReader{NewCredentials("read-user", "read-pass")}, writer)
	key := UfmAuth{Fabric: "test-fabric"}

	got, err := composite.GetCredentials(ctx, key)
	if err != nil || got == nil || *got != NewCredentials("read-user", "read-pass") {
		t.Fatalf("read = %v %v", got, err)
	}
	written := NewCredentials("written", "written-pass")
	if err := composite.SetCredentials(ctx, key, written); err != nil {
		t.Fatal(err)
	}
	// Reads still return the reader's value, not the written one.
	got, err = composite.GetCredentials(ctx, key)
	if err != nil || got == nil || *got != NewCredentials("read-user", "read-pass") {
		t.Fatalf("read after write = %v %v", got, err)
	}
	got, err = composite.GetCredentialsFromWriter(ctx, key)
	if err != nil || got == nil || *got != written {
		t.Fatalf("writer readback = %v %v", got, err)
	}
}

// Rust: ufm_mutation_blocker_rejects_every_writer_mutation and
// ufm_mutation_blocker_delegates_non_ufm_mutations.
func TestUfmMutationBlocker(t *testing.T) {
	ctx := context.Background()
	backend := NewMemoryStore()
	blocker := NewUfmCredentialMutationBlocker(backend)
	key := UfmAuth{Fabric: "test-fabric"}
	creds := NewCredentials("ufm-user", "ufm-password")
	for name, err := range map[string]error{
		"set":    blocker.SetCredentials(ctx, key, creds),
		"create": blocker.CreateCredentials(ctx, key, creds),
		"delete": blocker.DeleteCredentials(ctx, key),
	} {
		var se *Error
		if !errors.As(err, &se) || se.Kind != UfmCredentialMutationBlocked || se.Fabric != "test-fabric" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if got, err := blocker.GetCredentialsFromWriter(ctx, key); err != nil || got != nil {
		t.Errorf("writer read after blocked mutations = %v %v", got, err)
	}
	other := DpuUefi{SiteDefault()}
	if err := blocker.SetCredentials(ctx, other, creds); err != nil {
		t.Fatal(err)
	}
	if got, _ := backend.GetCredentialsFromWriter(ctx, other); got == nil || *got != creds {
		t.Errorf("delegated credential = %v", got)
	}
	wantMsg := `persistent backend credential mutation is disabled for UFM fabric "test-fabric" because local sources own all UFM credentials; ` +
		UfmLocalCredentialRemediation + "; " + UfmBackendSourceRemediation
	if got := blocker.SetCredentials(ctx, key, creds).Error(); got != wantMsg {
		t.Errorf("message = %q, want %q", got, wantMsg)
	}
}

// Rust: bmc_site_wide_root_v0_mutation_blocker_is_exact.
func TestBmcSiteWideRootV0MutationBlockerIsExact(t *testing.T) {
	ctx := context.Background()
	backend := NewMemoryStore()
	blocker := NewBmcSiteWideRootV0CredentialMutationBlocker(backend)
	creds := NewCredentials("root", "password")
	v0 := BmcCredentials{SiteWideRoot{}}
	v1 := BmcCredentials{SiteWideRootVersioned{Version: 1}}
	for name, err := range map[string]error{
		"set":    blocker.SetCredentials(ctx, v0, creds),
		"create": blocker.CreateCredentials(ctx, v0, creds),
		"delete": blocker.DeleteCredentials(ctx, v0),
	} {
		if kind, ok := KindOf(err); !ok || kind != BmcSiteWideRootV0CredentialMutationBlocked {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := blocker.SetCredentials(ctx, v1, creds); err != nil {
		t.Fatal(err)
	}
	if got, _ := backend.GetCredentialsFromWriter(ctx, v1); got == nil || *got != creds {
		t.Errorf("versioned root = %v", got)
	}
	if err := blocker.SetCredentials(ctx, BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}, creds); err != nil {
		t.Errorf("per-BMC root mutation blocked: %v", err)
	}
}
