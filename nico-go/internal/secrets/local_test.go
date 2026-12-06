package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func populatedSnapshot() *CredentialSnapshot {
	up := func(u, p string) *UsernamePassword { return &UsernamePassword{Username: u, Password: p} }
	return &CredentialSnapshot{
		DpuRedfishFactoryDefault:          up("drf-u", "drf-p"),
		DpuRedfishFactoryDefaultByModel:   map[DpuModel]UsernamePassword{DpuModelBlueField3: {"bf3-u", "bf3-p"}},
		DpuRedfishSiteDefault:             up("drs-u", "drs-p"),
		HostRedfishFactoryDefaultByVendor: map[BMCVendor]UsernamePassword{BMCVendorDell: {"dell-u", "dell-p"}},
		HostRedfishSiteDefault:            up("hrs-u", "hrs-p"),
		UfmAuthByFabric:                   map[string]UsernamePassword{"fabric-1": {"ufm-u", "ufm-p"}},
		DpuUefiFactoryDefault:             up("duf-u", "duf-p"),
		DpuUefiSiteDefault:                up("dus-u", "dus-p"),
		HostUefiSiteDefault:               up("hus-u", "hus-p"),
		NmxmAuthByID:                      map[string]UsernamePassword{"nmxm-1": {"nmxm-u", "nmxm-p"}},
		MqttAuthByCredentialType:          map[MqttCredentialType]UsernamePassword{MqttDpa: {"mqtt-u", "mqtt-p"}},
	}
}

// Rust: snapshot_lookups_return_expected_credentials and the other snapshot
// tests of crates/secrets/src/local_credentials/mod.rs.
func TestSnapshotLookups(t *testing.T) {
	snap := populatedSnapshot()
	some := func(u, p string) *Credentials { c := cred(u, p); return &c }
	cases := []struct {
		name string
		key  CredentialKey
		want *Credentials
	}{
		{"dpu redfish per-model", DpuRedfish{DpuHardwareDefault(DpuModelBlueField3)}, some("bf3-u", "bf3-p")},
		{"dpu redfish unknown falls back", DpuRedfish{DpuHardwareDefault(DpuModelUnknown)}, some("drf-u", "drf-p")},
		{"dpu redfish unconfigured model falls back", DpuRedfish{DpuHardwareDefault(DpuModelBlueField4)}, some("drf-u", "drf-p")},
		{"dpu redfish site", DpuRedfish{SiteDefault()}, some("drs-u", "drs-p")},
		{"host redfish dell", HostRedfish{HostHardwareDefault(BMCVendorDell)}, some("dell-u", "dell-p")},
		{"host redfish lenovo", HostRedfish{HostHardwareDefault(BMCVendorLenovo)}, nil},
		{"host redfish site", HostRedfish{SiteDefault()}, some("hrs-u", "hrs-p")},
		{"ufm", UfmAuth{Fabric: "fabric-1"}, some("ufm-u", "ufm-p")},
		{"ufm missing", UfmAuth{Fabric: "no-such-fabric"}, nil},
		{"dpu uefi factory", DpuUefi{DpuHardwareDefault(DpuModelUnknown)}, some("duf-u", "duf-p")},
		{"dpu uefi site", DpuUefi{SiteDefault()}, some("dus-u", "dus-p")},
		{"host uefi site", HostUefi{SiteDefault()}, some("hus-u", "hus-p")},
		{"nmxm", NmxM{NmxmID: "nmxm-1"}, some("nmxm-u", "nmxm-p")},
		{"mqtt dpa", MqttAuth{MqttDpa}, some("mqtt-u", "mqtt-p")},
		{"mqtt consumer", MqttAuth{MqttDsxExchangeConsumer}, nil},
		{"unsupported key", ExtensionService{ServiceID: "svc", Version: "1"}, nil},
		{"invalid combo dpu", DpuRedfish{HostHardwareDefault(BMCVendorDell)}, nil},
		{"invalid combo host", HostRedfish{DpuHardwareDefault(DpuModelUnknown)}, nil},
		{"bmc site wide root unset", BmcCredentials{SiteWideRoot{}}, nil},
		{"per-BMC root", BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}, nil},
	}
	for _, c := range cases {
		got := snap.Lookup(c.key)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	root := &CredentialSnapshot{BmcSiteWideRoot: &UsernamePassword{"bmc-u", "bmc-p"}}
	if got := root.Lookup(BmcCredentials{SiteWideRoot{}}); got == nil || *got != cred("bmc-u", "bmc-p") {
		t.Errorf("bmc site wide root = %v", got)
	}
	if got := root.Lookup(BmcCredentials{SiteWideRootVersioned{Version: 1}}); got != nil {
		t.Errorf("versioned root served from a snapshot: %v", got)
	}
	if got := (&CredentialSnapshot{}).Lookup(DpuUefi{SiteDefault()}); got != nil {
		t.Errorf("default snapshot = %v", got)
	}
	mi := &CredentialSnapshot{MachineIdentity: &MachineIdentityConfig{EncryptionKeys: map[string]string{"v1": "secret-1", "v2": "secret-2"}}}
	if got := mi.Lookup(MachineIdentityEncryptionKey{KeyID: "v1"}); got == nil || *got != cred("v1", "secret-1") {
		t.Errorf("v1 = %v", got)
	}
	if got := mi.Lookup(MachineIdentityEncryptionKey{KeyID: "v3"}); got != nil {
		t.Errorf("v3 = %v", got)
	}
}

func TestSnapshotJSON(t *testing.T) {
	doc := `{
	  "dpu_redfish_factory_default": {"username": "drf-u", "password": "drf-p"},
	  "dpu_redfish_factory_default_by_model": {"BlueField3": {"username": "bf3-u", "password": "bf3-p"}, "bf2": {"username": "x", "password": "y"}},
	  "host_redfish_factory_default_by_vendor": {"Dell": {"username": "dell-u", "password": "dell-p", "note": "ignored"}},
	  "ufm_auth_by_fabric": {"default": {"username": "ufm-u", "password": "ufm-p"}},
	  "mqtt_auth_by_credential_type": {"dsxexchangeconsumer": {"username": "consumer", "password": "pw"}},
	  "machine_identity": {"encryption_keys": {"kv1": "c2VjcmV0"}},
	  "bmc_site_wide_root": {"username": "root", "password": "site-pw"},
	  "dpu_uefi_site_default": null,
	  "some_future_field": 7
	}`
	var snap CredentialSnapshot
	if err := json.Unmarshal([]byte(doc), &snap); err != nil {
		t.Fatal(err)
	}
	check := func(key CredentialKey, want *Credentials) {
		t.Helper()
		got := snap.Lookup(key)
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("%s: got %v, want %v", key.ToKeyStr(), got, want)
		}
	}
	c := func(u, p string) *Credentials { v := cred(u, p); return &v }
	check(DpuRedfish{DpuHardwareDefault(DpuModelBlueField3)}, c("bf3-u", "bf3-p"))
	// "bf2" is not a serde variant name, so it lands under Unknown
	// (#[serde(other)]); BlueField2 falls back to the legacy default.
	check(DpuRedfish{DpuHardwareDefault(DpuModelUnknown)}, c("x", "y"))
	check(DpuRedfish{DpuHardwareDefault(DpuModelBlueField2)}, c("drf-u", "drf-p"))
	check(HostRedfish{HostHardwareDefault(BMCVendorDell)}, c("dell-u", "dell-p"))
	check(UfmAuth{Fabric: "default"}, c("ufm-u", "ufm-p"))
	check(MqttAuth{MqttDsxExchangeConsumer}, c("consumer", "pw"))
	check(MachineIdentityEncryptionKey{KeyID: "kv1"}, c("kv1", "c2VjcmV0"))
	check(BmcCredentials{SiteWideRoot{}}, c("root", "site-pw"))
	check(DpuUefi{SiteDefault()}, nil)

	for name, bad := range map[string]string{
		"missing password":     `{"bmc_site_wide_root": {"username": "root"}}`,
		"null password":        `{"bmc_site_wide_root": {"username": "root", "password": null}}`,
		"unknown mqtt type":    `{"mqtt_auth_by_credential_type": {"other": {"username": "u", "password": "p"}}}`,
		"scalar for a struct":  `{"bmc_site_wide_root": "root"}`,
		"null map entry":       `{"ufm_auth_by_fabric": {"default": null}}`,
		"duplicate field":      `{"bmc_site_wide_root": null, "bmc_site_wide_root": null}`,
		"not an object":        `[]`,
		"trailing characters":  `{} {}`,
		"number as a password": `{"bmc_site_wide_root": {"username": "root", "password": 5}}`,
	} {
		var s CredentialSnapshot
		if err := json.Unmarshal([]byte(bad), &s); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// figment's `Value::from_str`, including its own test table for the values
// that stay strings.
func TestParseFigmentValue(t *testing.T) {
	cases := []struct {
		in   string
		kind envValueKind
		str  string
	}{
		{"true", envBool, "true"},
		{"  false  ", envBool, "false"},
		{`"false"`, envString, "false"},
		{`"true"`, envString, "true"},
		{"1", envNum, "1"},
		{" -2", envNum, "-2"},
		{" 123 ", envNum, "123"},
		{"+5", envNum, "+5"},
		{"1.2", envNum, "1.2"},
		{"  3.14159", envNum, "3.14159"},
		{`"a"`, envString, "a"},
		{"a ", envString, "a"},
		{"   a ", envString, "a"},
		{`" a"`, envString, " a"},
		{`"a  "`, envString, "a  "},
		{`"\t"`, envString, "\t"},
		{`"a\"b"`, envString, `a"b`},
		{`"A"`, envString, "A"},
		{"'x'", envString, "x"},
		{"'xy'", envString, "'xy'"},
		{"operator", envString, "operator"},
		{"", envString, ""},
		{"trueish", envString, "trueish"},
		{" trueish", envString, " trueish"},
		{"1.2.3", envString, "1.2.3"},
		{"12ab", envString, "12ab"},
		{"99999999999999999999999999", envString, "99999999999999999999999999"},
		{"Abcdefghijk1234!", envString, "Abcdefghijk1234!"},
		{"pa$$w0rd^%@!~_", envString, "pa$$w0rd^%@!~_"},
		{" pass,word ", envString, " pass,word "},
		{"pass]word", envString, "pass]word"},
		{`"unterminated`, envString, `"unterminated`},
		{`"a" b`, envString, `"a" b`},
		{`"bad \q escape"`, envString, `"bad \q escape"`},
		{"c2VjcmV0LWtleS1tYXRlcmlhbA==", envString, "c2VjcmV0LWtleS1tYXRlcmlhbA=="},
		{"[1, 2]", envStructured, "[1, 2]"},
		{"{a=1}", envStructured, "{a=1}"},
	}
	for _, c := range cases {
		got := parseFigmentValue(c.in)
		if got.kind != c.kind || got.str != c.str {
			t.Errorf("parseFigmentValue(%q) = {%d %q}, want {%d %q}", c.in, got.kind, got.str, c.kind, c.str)
		}
	}
}

func envName(parts ...string) string {
	return "CARBIDE_STATIC_CREDENTIAL__" + strings.Join(parts, "__")
}

func getEnv(t *testing.T, config EnvCredentialsConfig, key CredentialKey) *Credentials {
	t.Helper()
	provider, err := NewEnvCredentials(config)
	if err != nil {
		t.Fatal(err)
	}
	got, err := provider.GetCredentials(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The Rust tests of crates/secrets/src/local_credentials/env.rs.
func TestEnvCredentials(t *testing.T) {
	siteUefi := DpuUefi{SiteDefault()}

	t.Run("parses credentials from env config style", func(t *testing.T) {
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"), "operator")
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), "secret")
		if got := getEnv(t, EnvCredentialsConfig{}, siteUefi); got == nil || *got != cred("operator", "secret") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("parses ufm credentials from documented names", func(t *testing.T) {
		t.Setenv(envName("UFM_AUTH_BY_FABRIC", "DEFAULT", "USERNAME"), "operator")
		t.Setenv(envName("UFM_AUTH_BY_FABRIC", "DEFAULT", "PASSWORD"), "token")
		if got := getEnv(t, EnvCredentialsConfig{}, UfmAuth{Fabric: "default"}); got == nil || *got != cred("operator", "token") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("snapshots env at startup", func(t *testing.T) {
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"), "operator")
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), "initial")
		provider, err := NewEnvCredentials(EnvCredentialsConfig{})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), "updated")
		if got, _ := provider.GetCredentials(context.Background(), siteUefi); got == nil || *got != cred("operator", "initial") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("reads mqtt credentials for every type", func(t *testing.T) {
		for envKey, typ := range map[string]MqttCredentialType{
			"DPA": MqttDpa, "DSXEXCHANGEEVENTBUS": MqttDsxExchangeEventBus, "DSXEXCHANGECONSUMER": MqttDsxExchangeConsumer,
		} {
			t.Run(envKey, func(t *testing.T) {
				t.Setenv(envName("MQTT_AUTH_BY_CREDENTIAL_TYPE", envKey, "USERNAME"), "mqtt-user")
				t.Setenv(envName("MQTT_AUTH_BY_CREDENTIAL_TYPE", envKey, "PASSWORD"), "mqtt-pass")
				if got := getEnv(t, EnvCredentialsConfig{}, MqttAuth{typ}); got == nil || *got != cred("mqtt-user", "mqtt-pass") {
					t.Fatalf("got %v", got)
				}
			})
		}
	})
	t.Run("custom prefix, site-wide bmc root and machine identity", func(t *testing.T) {
		prefix := "NICO_GO_TEST_PREC_"
		t.Setenv("NICO_GO_TEST_PREC__BMC_SITE_WIDE_ROOT__USERNAME", "root")
		t.Setenv("NICO_GO_TEST_PREC__BMC_SITE_WIDE_ROOT__PASSWORD", "Site-Wide-Pw-0001!")
		t.Setenv("NICO_GO_TEST_PREC__MACHINE_IDENTITY__ENCRYPTION_KEYS__KV1", "c2VjcmV0")
		t.Setenv("NICO_GO_TEST_PREC__UNRELATED__THING", "true")
		// A value under the default prefix must not leak into this one.
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"), "operator")
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), "secret")
		config := EnvCredentialsConfig{Prefix: &prefix}
		if got := getEnv(t, config, BmcCredentials{SiteWideRoot{}}); got == nil || *got != cred("root", "Site-Wide-Pw-0001!") {
			t.Fatalf("bmc root = %v", got)
		}
		if got := getEnv(t, config, MachineIdentityEncryptionKey{KeyID: "kv1"}); got == nil || *got != cred("kv1", "c2VjcmV0") {
			t.Fatalf("machine identity = %v", got)
		}
		if got := getEnv(t, config, siteUefi); got != nil {
			t.Fatalf("other prefix leaked: %v", got)
		}
	})
	t.Run("vendor keys are lowercased and so land under Unknown", func(t *testing.T) {
		t.Setenv(envName("HOST_REDFISH_FACTORY_DEFAULT_BY_VENDOR", "DELL", "USERNAME"), "root")
		t.Setenv(envName("HOST_REDFISH_FACTORY_DEFAULT_BY_VENDOR", "DELL", "PASSWORD"), "calvin")
		if got := getEnv(t, EnvCredentialsConfig{}, HostRedfish{HostHardwareDefault(BMCVendorDell)}); got != nil {
			t.Fatalf("dell = %v", got)
		}
		if got := getEnv(t, EnvCredentialsConfig{}, HostRedfish{HostHardwareDefault(BMCVendorUnknown)}); got == nil || *got != cred("root", "calvin") {
			t.Fatalf("unknown = %v", got)
		}
	})
	t.Run("invalid values fail construction", func(t *testing.T) {
		for name, vars := range map[string]map[string]string{
			"missing password":  {envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"): "operator"},
			"numeric password":  {envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"): "operator", envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"): "12345"},
			"boolean username":  {envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"): "true", envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"): "x"},
			"scalar for struct": {envName("DPU_UEFI_SITE_DEFAULT"): "operator"},
			"unknown mqtt type": {envName("MQTT_AUTH_BY_CREDENTIAL_TYPE", "OTHER", "USERNAME"): "u", envName("MQTT_AUTH_BY_CREDENTIAL_TYPE", "OTHER", "PASSWORD"): "p"},
		} {
			t.Run(name, func(t *testing.T) {
				for k, v := range vars {
					t.Setenv(k, v)
				}
				_, err := NewEnvCredentials(EnvCredentialsConfig{})
				if kind, ok := KindOf(err); !ok || kind != GenericError {
					t.Fatalf("err = %v", err)
				}
				if !strings.HasPrefix(err.Error(), "Secrets operation failed: invalid static credentials from env prefix CARBIDE_STATIC_CREDENTIAL__: ") {
					t.Errorf("message = %q", err.Error())
				}
			})
		}
		t.Run("structured value is reported as unported", func(t *testing.T) {
			t.Setenv(envName("DPU_UEFI_SITE_DEFAULT"), `{username="a",password="b"}`)
			_, err := NewEnvCredentials(EnvCredentialsConfig{})
			if !errors.Is(err, ErrUnported) {
				t.Fatalf("err = %v", err)
			}
		})
	})
	t.Run("a quoted numeric password is a string", func(t *testing.T) {
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"), "operator")
		t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), `"12345"`)
		if got := getEnv(t, EnvCredentialsConfig{}, siteUefi); got == nil || *got != cred("operator", "12345") {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("enabled and prefix fall back to the environment", func(t *testing.T) {
		if (EnvCredentialsConfig{}).IsEnabled() {
			t.Error("enabled by default")
		}
		t.Setenv("CARBIDE_CREDENTIALS_ENV_ENABLED", "true")
		if !(EnvCredentialsConfig{}).IsEnabled() {
			t.Error("CARBIDE_CREDENTIALS_ENV_ENABLED=true ignored")
		}
		off := false
		if (EnvCredentialsConfig{Enabled: &off}).IsEnabled() {
			t.Error("config value does not win")
		}
		t.Setenv("CARBIDE_CREDENTIALS_ENV_ENABLED", "TRUE")
		if (EnvCredentialsConfig{}).IsEnabled() {
			t.Error("TRUE parsed as a bool")
		}
		if got := (EnvCredentialsConfig{}).EnvPrefix(); got != "CARBIDE_STATIC_CREDENTIAL_" {
			t.Errorf("default prefix = %q", got)
		}
		t.Setenv("CARBIDE_CREDENTIALS_ENV_PREFIX", "OTHER_")
		if got := (EnvCredentialsConfig{}).EnvPrefix(); got != "OTHER_" {
			t.Errorf("env prefix = %q", got)
		}
	})
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFileCredentialsWatcher(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "static-creds.json")
	interval := 20 * time.Millisecond
	config := FileCredentialsConfig{Path: &path, PollInterval: &interval}
	siteUefi := DpuUefi{SiteDefault()}

	if _, err := NewFileCredentialsWatcher(config); err == nil || !strings.Contains(err.Error(), "is not accessible") {
		t.Fatalf("missing file error = %v", err)
	}
	zero := time.Duration(0)
	writeFile(t, path, `{"dpu_uefi_site_default": {"username": "file-user", "password": "file-password"}}`)
	_, err := NewFileCredentialsWatcher(FileCredentialsConfig{Path: &path, PollInterval: &zero})
	if err == nil || err.Error() != "Secrets operation failed: credentials.file.poll_interval must be greater than zero" {
		t.Fatalf("zero interval error = %v", err)
	}

	watcher, err := NewFileCredentialsWatcher(config)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if got, _ := watcher.GetCredentials(ctx, siteUefi); got == nil || *got != cred("file-user", "file-password") {
		t.Fatalf("initial = %v", got)
	}

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	writeFile(t, path, `{"dpu_uefi_site_default": {"username": "file-user", "password": "rotated"}}`)
	waitFor("reload", func() bool {
		got, _ := watcher.GetCredentials(ctx, siteUefi)
		return got != nil && *got == cred("file-user", "rotated")
	})

	// A failed reload keeps the last valid snapshot.
	writeFile(t, path, `{"dpu_uefi_site_default": `)
	waitFor("reload error", func() bool { return watcher.LastReloadError() != nil })
	if got, _ := watcher.GetCredentials(ctx, siteUefi); got == nil || *got != cred("file-user", "rotated") {
		t.Fatalf("after failed reload = %v", got)
	}
	writeFile(t, path, `{"dpu_uefi_site_default": {"username": "file-user", "password": "again"}}`)
	waitFor("recovery", func() bool {
		got, _ := watcher.GetCredentials(ctx, siteUefi)
		return got != nil && *got == cred("file-user", "again")
	})
	if watcher.LastReloadError() != nil {
		t.Errorf("reload error not cleared: %v", watcher.LastReloadError())
	}

	// YAML is not ported: a YAML file fails construction with a clear error.
	yamlPath := filepath.Join(t.TempDir(), "static-creds.yaml")
	writeFile(t, yamlPath, "dpu_uefi_site_default:\n  username: file-user\n  password: file-password\n")
	_, err = NewFileCredentialsWatcher(FileCredentialsConfig{Path: &yamlPath, PollInterval: &interval})
	if !errors.Is(err, ErrUnported) {
		t.Fatalf("yaml error = %v", err)
	}

	if (FileCredentialsConfig{}).IsEnabled() {
		t.Error("enabled by default")
	}
	if got := (FileCredentialsConfig{}).FilePath(); got != "secrets.yaml" {
		t.Errorf("default path = %q", got)
	}
	if got := (FileCredentialsConfig{}).Interval(); got != 60*time.Second {
		t.Errorf("default interval = %v", got)
	}
	t.Setenv("CARBIDE_CREDENTIALS_FILE_ENABLED", "true")
	t.Setenv("CARBIDE_CREDENTIALS_FILE_PATH", "/x/creds.json")
	if !(FileCredentialsConfig{}).IsEnabled() || (FileCredentialsConfig{}).FilePath() != "/x/creds.json" {
		t.Error("environment fallback ignored")
	}
}
