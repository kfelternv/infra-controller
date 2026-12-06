package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func strptr(s string) *string { return &s }

func memoryConfig() Config { return Config{CredentialStore: strptr("memory")} }

func TestNewCredentialManagerMemory(t *testing.T) {
	ctx := context.Background()
	res, err := NewCredentialManager(ctx, memoryConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if res.SecretsContext != nil {
		t.Error("memory store has a secrets context")
	}
	key := BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}
	mgr := res.CredentialManager
	if got, err := mgr.GetCredentials(ctx, key); err != nil || got != nil {
		t.Fatalf("empty = %v %v", got, err)
	}
	if err := mgr.SetCredentials(ctx, key, cred("root", "pw")); err != nil {
		t.Fatal(err)
	}
	if got, _ := mgr.GetCredentials(ctx, key); got == nil || *got != cred("root", "pw") {
		t.Fatalf("got %v", got)
	}
	if err := mgr.CreateCredentials(ctx, key, cred("root", "pw2")); err == nil {
		t.Error("duplicate create succeeded")
	}
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatal(err)
	}
	if got, _ := mgr.GetCredentials(ctx, key); got != nil {
		t.Fatalf("after delete = %v", got)
	}
}

func TestNewCredentialManagerStoreSelection(t *testing.T) {
	ctx := context.Background()

	t.Setenv("CARBIDE_CREDENTIAL_STORE", "memory")
	res, err := NewCredentialManager(ctx, Config{}, nil)
	if err != nil {
		t.Fatalf("CARBIDE_CREDENTIAL_STORE=memory: %v", err)
	}
	res.Close()

	_, err = NewCredentialManager(ctx, Config{CredentialStore: strptr("vault")}, nil)
	if !errors.Is(err, ErrUnported) || !strings.Contains(err.Error(), "the vault credential store (no [secrets] section)") {
		t.Errorf("vault store error = %v", err)
	}
	_, err = NewCredentialManager(ctx, Config{CredentialStore: strptr("etcd")}, nil)
	if err == nil || err.Error() != `invalid CARBIDE_CREDENTIAL_STORE value "etcd": expected "vault" or "memory"` {
		t.Errorf("invalid store error = %v", err)
	}

	value := base64.StdEncoding.EncodeToString(make([]byte, 32))
	integrated := KmsConfig{Active: "local", Providers: map[string]KmsProviderConfig{
		"local": {Type: "integrated", Keys: map[string]KeySource{"k1": {Value: &value}}},
	}}
	routing := map[string]string{"/": "k1"}
	cases := map[string]struct {
		secrets  SecretsConfig
		unported bool
		contains string
	}{
		"default backends are vault": {SecretsConfig{Kms: integrated, Routing: routing, Writer: BackendPostgres}, true, "[secrets] backends"},
		"vault in backends":          {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{BackendPostgres, BackendVault}, Writer: BackendPostgres}, true, "[secrets] backends"},
		"default writer is vault":    {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{BackendPostgres}}, true, "[secrets] writer"},
		"import from vault":          {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres, ImportFrom: "vault"}, true, "[secrets] import_from"},
		"empty backends":             {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{}, Writer: BackendPostgres}, false, "[secrets].backends is empty"},
		"backend named twice":        {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{BackendPostgres, BackendPostgres}, Writer: BackendPostgres}, false, "more than once"},
		"no catch-all route":         {SecretsConfig{Kms: integrated, Routing: map[string]string{"machines/bmc": "k1"}, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres}, false, "catch-all"},
		"routed key not in active provider": {SecretsConfig{Kms: integrated, Routing: map[string]string{"/": "k2"}, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres},
			false, `routing assigns "k2" (prefix ""), but the active KMS provider "local" does not have that key`},
		"active provider missing": {SecretsConfig{Kms: KmsConfig{Active: "other", Providers: integrated.Providers}, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres},
			false, `active KMS provider "other" not found`},
		"kek in two providers": {SecretsConfig{Kms: KmsConfig{Active: "local", Providers: map[string]KmsProviderConfig{
			"local": integrated.Providers["local"], "second": integrated.Providers["local"],
		}}, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres}, false, `kek_id "k1" exists in more than one KMS provider`},
		"transit provider": {SecretsConfig{Kms: KmsConfig{Active: "t", Providers: map[string]KmsProviderConfig{"t": {Type: "transit"}}}, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres},
			true, "transit KMS provider"},
		"kmip provider": {SecretsConfig{Kms: KmsConfig{Active: "k", Providers: map[string]KmsProviderConfig{"k": {Type: "kmip"}}}, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres},
			true, "KMIP KMS provider"},
		"postgres without a pool": {SecretsConfig{Kms: integrated, Routing: routing, Backends: []CredentialBackend{BackendPostgres}, Writer: BackendPostgres}, false, "requires a database pool"},
	}
	for name, c := range cases {
		secrets := c.secrets
		_, err := NewCredentialManager(ctx, Config{Secrets: &secrets}, nil)
		if err == nil || !strings.Contains(err.Error(), c.contains) || errors.Is(err, ErrUnported) != c.unported {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Local overrides are read before the store, in env -> file order, and the
// source policies change precedence and mutation rights
// (Rust: local_credential_readers, credential_writer_with_local_source_policies).
func TestNewCredentialManagerLocalOverridesAndPolicies(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "creds.json")
	writeFile(t, path, `{
	  "bmc_site_wide_root": {"username": "root", "password": "file-root"},
	  "dpu_uefi_site_default": {"username": "file-user", "password": "file-password"},
	  "ufm_auth_by_fabric": {"default": {"username": "ufm", "password": "file-ufm"}}
	}`)
	t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "USERNAME"), "env-user")
	t.Setenv(envName("DPU_UEFI_SITE_DEFAULT", "PASSWORD"), "env-password")
	on := true
	base := func() Config {
		cfg := memoryConfig()
		cfg.Env = EnvCredentialsConfig{Enabled: &on}
		cfg.CredentialsFile = &CredentialFileSource{Path: path, PollInterval: time.Minute}
		return cfg
	}
	rootV0 := BmcCredentials{SiteWideRoot{}}
	siteUefi := DpuUefi{SiteDefault()}
	ufm := UfmAuth{Fabric: "default"}
	otherUfm := UfmAuth{Fabric: "other"}
	get := func(t *testing.T, mgr CredentialManager, key CredentialKey) *Credentials {
		t.Helper()
		got, err := mgr.GetCredentials(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	is := func(got *Credentials, want Credentials) bool { return got != nil && *got == want }

	t.Run("local first", func(t *testing.T) {
		res, err := NewCredentialManager(ctx, base(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		mgr := res.CredentialManager
		// env takes precedence over file, file over the store.
		if got := get(t, mgr, siteUefi); !is(got, cred("env-user", "env-password")) {
			t.Errorf("site uefi = %v", got)
		}
		if got := get(t, mgr, rootV0); !is(got, cred("root", "file-root")) {
			t.Errorf("root v0 = %v", got)
		}
		// Writes go to the store; a locally supplied key keeps reading the
		// local value while the writer holds the written one.
		if err := mgr.SetCredentials(ctx, rootV0, cred("root", "stored")); err != nil {
			t.Fatal(err)
		}
		if got := get(t, mgr, rootV0); !is(got, cred("root", "file-root")) {
			t.Errorf("root v0 after write = %v", got)
		}
		if got, _ := mgr.GetCredentialsFromWriter(ctx, rootV0); !is(got, cred("root", "stored")) {
			t.Errorf("writer readback = %v", got)
		}
		// A key no local source has falls through to the store.
		perBMC := BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}
		if got := get(t, mgr, perBMC); got != nil {
			t.Errorf("per-BMC root before write = %v", got)
		}
		_ = mgr.SetCredentials(ctx, perBMC, cred("root", "bmc-pw"))
		if got := get(t, mgr, perBMC); !is(got, cred("root", "bmc-pw")) {
			t.Errorf("per-BMC root = %v", got)
		}
	})

	t.Run("backend owns root v0 and ufm", func(t *testing.T) {
		cfg := base()
		cfg.BmcSiteWideRootSource = BmcRootSourceBackend
		cfg.UfmSource = UfmSourceBackend
		res, err := NewCredentialManager(ctx, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		mgr := res.CredentialManager
		if got := get(t, mgr, rootV0); got != nil {
			t.Errorf("local root v0 visible: %v", got)
		}
		if got := get(t, mgr, ufm); got != nil {
			t.Errorf("local ufm visible: %v", got)
		}
		if got := get(t, mgr, siteUefi); !is(got, cred("env-user", "env-password")) {
			t.Errorf("site uefi = %v", got)
		}
		_ = mgr.SetCredentials(ctx, rootV0, cred("root", "stored"))
		if got := get(t, mgr, rootV0); !is(got, cred("root", "stored")) {
			t.Errorf("root v0 from backend = %v", got)
		}
	})

	t.Run("local owns root v0 and ufm", func(t *testing.T) {
		cfg := base()
		cfg.BmcSiteWideRootSource = BmcRootSourceLocal
		cfg.UfmSource = UfmSourceLocal
		res, err := NewCredentialManager(ctx, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		mgr := res.CredentialManager
		if got := get(t, mgr, rootV0); !is(got, cred("root", "file-root")) {
			t.Errorf("root v0 = %v", got)
		}
		if got := get(t, mgr, ufm); !is(got, cred("ufm", "file-ufm")) {
			t.Errorf("ufm = %v", got)
		}
		_, err = mgr.GetCredentials(ctx, otherUfm)
		if kind, ok := KindOf(err); !ok || kind != UfmCredentialReadBlocked {
			t.Errorf("missing local ufm error = %v", err)
		}
		if kind, ok := KindOf(mgr.SetCredentials(ctx, rootV0, cred("root", "x"))); !ok || kind != BmcSiteWideRootV0CredentialMutationBlocked {
			t.Error("root v0 mutation not blocked")
		}
		if kind, ok := KindOf(mgr.DeleteCredentials(ctx, ufm)); !ok || kind != UfmCredentialMutationBlocked {
			t.Error("ufm mutation not blocked")
		}
		v1 := BmcCredentials{SiteWideRootVersioned{Version: 1}}
		if err := mgr.SetCredentials(ctx, v1, cred("root", "v1")); err != nil {
			t.Fatal(err)
		}
		if got := get(t, mgr, v1); !is(got, cred("root", "v1")) {
			t.Errorf("v1 = %v", got)
		}
	})

	t.Run("local root v0 missing is a blocked read", func(t *testing.T) {
		cfg := memoryConfig()
		cfg.BmcSiteWideRootSource = BmcRootSourceLocal
		res, err := NewCredentialManager(ctx, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		_, err = res.CredentialManager.GetCredentials(ctx, rootV0)
		if kind, ok := KindOf(err); !ok || kind != BmcSiteWideRootV0CredentialReadBlocked {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("local ufm validation", func(t *testing.T) {
		cfg := base()
		cfg.UfmSource = UfmSourceLocal
		cfg.IBEnabled = true
		cfg.IBFabrics = []UfmFabricAuth{{Fabric: "default"}, {Fabric: "certs", Auth: "client_certificate"}}
		res, err := NewCredentialManager(ctx, cfg, nil)
		if err != nil {
			t.Fatalf("valid local ufm: %v", err)
		}
		res.Close()
		cfg.IBFabrics = append(cfg.IBFabrics, UfmFabricAuth{Fabric: "missing", Auth: "token"})
		_, err = NewCredentialManager(ctx, cfg, nil)
		var se *Error
		if !errors.As(err, &se) || se.Kind != UfmCredentialReadBlocked || se.Fabric != "missing" {
			t.Errorf("missing fabric error = %v", err)
		}
		cfg.IBEnabled = false
		res, err = NewCredentialManager(ctx, cfg, nil)
		if err != nil {
			t.Fatalf("IB disabled skips validation: %v", err)
		}
		res.Close()
	})
}
