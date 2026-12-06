package secrets

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Port of the credential part of `setup_resources` in
// crates/api/src/resources.rs: local override readers, source policies, and
// the choice of persistent backend and writer.

// CredentialBackend is a persistent credential backend named in
// `[secrets].backends` and `[secrets].writer`.
type CredentialBackend string

const (
	BackendPostgres CredentialBackend = "postgres"
	BackendVault    CredentialBackend = "vault"
)

// UfmCredentialSource is `credentials.ufm_source`.
type UfmCredentialSource string

const (
	UfmSourceLocalFirst UfmCredentialSource = "local_first"
	UfmSourceBackend    UfmCredentialSource = "backend"
	UfmSourceLocal      UfmCredentialSource = "local"
)

// BmcSiteWideRootSource is `credentials.bmc_site_wide_root_source`.
type BmcSiteWideRootSource string

const (
	BmcRootSourceLocalFirst BmcSiteWideRootSource = "local_first"
	BmcRootSourceBackend    BmcSiteWideRootSource = "backend"
	BmcRootSourceLocal      BmcSiteWideRootSource = "local"
)

// KmsProviderConfig is one named KMS provider (`[secrets.kms.providers.X]`).
// Type is "integrated", "transit" or "kmip"; only integrated is ported.
type KmsProviderConfig struct {
	Type string
	// Keys maps kek_id to key source, for the integrated provider.
	Keys map[string]KeySource
}

// KmsConfig is `[secrets.kms]`.
type KmsConfig struct {
	// Active names the provider that wraps DEKs for new writes.
	Active    string
	Providers map[string]KmsProviderConfig
}

// SecretsConfig is the `[secrets]` config section.
type SecretsConfig struct {
	Kms KmsConfig
	// Routing maps path prefixes to the kek_id for new writes; a "/"
	// catch-all is required.
	Routing map[string]string
	// Backends is the persistent-backend read order. Nil means the default,
	// ["vault"]; an explicitly empty list is rejected.
	Backends []CredentialBackend
	// Writer is where new writes go. Empty means the default, vault.
	Writer CredentialBackend
	// ImportFrom is "" or "vault". The one-time Vault import is not ported.
	ImportFrom string
}

// UfmFabricAuth says what `validate_local_ufm_credentials` needs to know
// about one configured IB fabric: its `auth` mode, "" when unset,
// "client_certificate" or "token".
type UfmFabricAuth struct {
	Fabric string
	Auth   string
}

// CredentialFileSource is `[credentials.file]`: when set it overrides the
// legacy environment-selected file source.
type CredentialFileSource struct {
	Path         string
	PollInterval time.Duration
}

// Config collects the settings `setup_resources` reads for credentials.
type Config struct {
	// CredentialStore is CARBIDE_CREDENTIAL_STORE. Nil reads the process
	// environment; unset there means "vault". Only consulted without a
	// [secrets] section.
	CredentialStore *string
	// Env and File are the legacy environment-configured local sources.
	Env  EnvCredentialsConfig
	File FileCredentialsConfig
	// CredentialsFile is `[credentials.file]`.
	CredentialsFile *CredentialFileSource
	// UfmSource and BmcSiteWideRootSource default to local_first when empty.
	UfmSource             UfmCredentialSource
	BmcSiteWideRootSource BmcSiteWideRootSource
	// IBEnabled and IBFabrics feed the local UFM credential validation run
	// when UfmSource is local.
	IBEnabled bool
	IBFabrics []UfmFabricAuth
	// Secrets is the `[secrets]` section, nil when absent.
	Secrets *SecretsConfig
}

// SecretsContext holds the KMS and routing handles of a configured Postgres
// backend. Nil when the `[secrets]` section is absent.
type SecretsContext struct {
	Routing *SecretRouting
	Kms     KmsBackend
}

// Resources is what NewCredentialManager builds.
type Resources struct {
	CredentialManager CredentialManager
	SecretsContext    *SecretsContext
	// closers stop the file watcher.
	closers []func()
}

// Close stops background work (the credential file watcher).
func (r *Resources) Close() {
	for _, c := range r.closers {
		c()
	}
}

// ValidateBackends mirrors `validate_backends`: the list must be non-empty
// and name no backend twice.
func ValidateBackends(backends []CredentialBackend) error {
	if len(backends) == 0 {
		return fmt.Errorf("[secrets].backends is empty; at least one backend (postgres or vault) is required")
	}
	seen := map[CredentialBackend]bool{}
	for _, b := range backends {
		if seen[b] {
			return fmt.Errorf("[secrets].backends names a backend more than once")
		}
		seen[b] = true
	}
	return nil
}

// errVaultUnported is returned wherever Core would build or use its Vault
// client.
func errVaultUnported(setting string) error {
	return unported(fmt.Sprintf("vault credential backend (crates/secrets/src/forge_vault.rs), required by %s", setting))
}

// localCredentialReaders mirrors `local_credential_readers`.
func localCredentialReaders(ctx context.Context, cfg Config) ([]CredentialReader, []func(), error) {
	var readers []CredentialReader
	var closers []func()
	if cfg.Env.IsEnabled() {
		env, err := NewEnvCredentials(cfg.Env)
		if err != nil {
			return nil, nil, err
		}
		readers = append(readers, env)
	}
	fileConfig := cfg.File
	if cfg.CredentialsFile != nil {
		enabled := true
		path := cfg.CredentialsFile.Path
		interval := cfg.CredentialsFile.PollInterval
		fileConfig = FileCredentialsConfig{Enabled: &enabled, Path: &path, PollInterval: &interval}
	}
	if fileConfig.IsEnabled() {
		watcher, err := NewFileCredentialsWatcher(fileConfig)
		if err != nil {
			return nil, nil, err
		}
		readers = append(readers, watcher)
		closers = append(closers, watcher.Close)
	}

	switch cfg.UfmSource {
	case "", UfmSourceLocalFirst:
	case UfmSourceBackend:
		readers = []CredentialReader{NewNonUfmCredentialReader(NewChainedCredentialReader(readers))}
	case UfmSourceLocal:
		if err := validateLocalUfmCredentials(ctx, cfg, readers); err != nil {
			return nil, closers, err
		}
		readers = append(readers, UfmBackendCredentialBlocker{})
	default:
		return nil, closers, fmt.Errorf("unknown credentials.ufm_source %q", string(cfg.UfmSource))
	}

	switch cfg.BmcSiteWideRootSource {
	case "", BmcRootSourceLocalFirst:
	case BmcRootSourceBackend:
		readers = []CredentialReader{NewNonBmcSiteWideRootV0CredentialReader(NewChainedCredentialReader(readers))}
	case BmcRootSourceLocal:
		readers = append(readers, BmcSiteWideRootV0BackendCredentialBlocker{})
	default:
		return nil, closers, fmt.Errorf("unknown credentials.bmc_site_wide_root_source %q", string(cfg.BmcSiteWideRootSource))
	}
	return readers, closers, nil
}

// validateLocalUfmCredentials mirrors `validate_local_ufm_credentials`.
func validateLocalUfmCredentials(ctx context.Context, cfg Config, localReaders []CredentialReader) error {
	if !cfg.IBEnabled {
		return nil
	}
	for _, definition := range cfg.IBFabrics {
		// Explicit certificate authentication has no credential prerequisite.
		if definition.Auth == "client_certificate" {
			continue
		}
		key := UfmAuth{Fabric: definition.Fabric}
		// Validate the first local entry only, matching reader-chain
		// precedence.
		var local *Credentials
		for _, reader := range localReaders {
			credentials, err := reader.GetCredentials(ctx, key)
			if err != nil {
				return err
			}
			if credentials != nil {
				local = credentials
				break
			}
		}
		if local == nil {
			return &Error{Kind: UfmCredentialReadBlocked, Fabric: definition.Fabric}
		}
		if definition.Auth == "token" && strings.TrimSpace(local.Password) == "" {
			return fmt.Errorf("UFM fabric %s sets auth = \"token\", but its local UFM credential has an empty password",
				rustDebugString(definition.Fabric))
		}
	}
	return nil
}

// buildKmsBackend mirrors `build_kms_backend`: construct every named
// provider, check the routed KEKs against the active one, reject a kek_id
// held by two providers, and combine them.
func buildKmsBackend(cfg *SecretsConfig, routing *SecretRouting) (KmsBackend, error) {
	names := make([]string, 0, len(cfg.Kms.Providers))
	for name := range cfg.Kms.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	built := map[string]KmsBackend{}
	for _, name := range names {
		providerConfig := cfg.Kms.Providers[name]
		switch providerConfig.Type {
		case "integrated":
			provider, err := NewIntegratedKmsProviderFromConfig(providerConfig.Keys)
			if err != nil {
				return nil, fmt.Errorf("KMS provider %s key configuration: %w", rustDebugString(name), err)
			}
			built[name] = provider
		case "transit":
			return nil, unported(fmt.Sprintf("transit KMS provider %s (crates/kms-provider/src/providers/transit.rs)", rustDebugString(name)))
		case "kmip":
			return nil, unported(fmt.Sprintf("KMIP KMS provider %s (crates/kms-provider/src/providers/kmip.rs)", rustDebugString(name)))
		default:
			return nil, fmt.Errorf("KMS provider %s has unknown type %q", rustDebugString(name), providerConfig.Type)
		}
	}
	active, ok := built[cfg.Kms.Active]
	if !ok {
		return nil, fmt.Errorf("active KMS provider %s not found; configured providers: %q", rustDebugString(cfg.Kms.Active), names)
	}
	for _, route := range routing.Routes() {
		prefix, kekID := route[0], route[1]
		if !active.CanDecryptKek(kekID) {
			return nil, fmt.Errorf("routing assigns %s (prefix %s), but the active KMS provider %s does not have that key",
				rustDebugString(kekID), rustDebugString(prefix), rustDebugString(cfg.Kms.Active))
		}
	}
	owners := map[string][]string{}
	for _, name := range names {
		seen := map[string]bool{}
		for _, kekID := range built[name].KekIDs() {
			if seen[kekID] {
				continue
			}
			seen[kekID] = true
			owners[kekID] = append(owners[kekID], name)
		}
	}
	kekIDs := make([]string, 0, len(owners))
	for kekID := range owners {
		kekIDs = append(kekIDs, kekID)
	}
	sort.Strings(kekIDs)
	for _, kekID := range kekIDs {
		if len(owners[kekID]) > 1 {
			return nil, fmt.Errorf("kek_id %s exists in more than one KMS provider (%q); unwraps would be ambiguous",
				rustDebugString(kekID), owners[kekID])
		}
	}
	providers := make([]KmsBackend, 0, len(names))
	for _, name := range names {
		providers = append(providers, built[name])
	}
	return NewMultiKmsProvider(active, providers), nil
}

// NewCredentialManager mirrors the credential part of `setup_resources`.
//
// With a [secrets] section the reader chain is the local overrides followed
// by the configured backends, and writes go to the configured writer.
// Without it the store comes from CARBIDE_CREDENTIAL_STORE: "memory", or
// "vault" (the default), which is not ported and fails here.
//
// pool is only used by the Postgres backend and may be nil otherwise.
func NewCredentialManager(ctx context.Context, cfg Config, pool *sql.DB) (*Resources, error) {
	credentialStore := "vault"
	if cfg.CredentialStore != nil {
		credentialStore = *cfg.CredentialStore
	} else if v, ok := os.LookupEnv("CARBIDE_CREDENTIAL_STORE"); ok {
		credentialStore = v
	}

	// Core builds its shared Vault client first whenever a setting names
	// it, so those settings fail the boot before anything else.
	if cfg.Secrets != nil {
		backends := cfg.Secrets.Backends
		if backends == nil {
			backends = []CredentialBackend{BackendVault}
		}
		for _, b := range backends {
			if b == BackendVault {
				return nil, errVaultUnported("[secrets] backends")
			}
		}
		if cfg.Secrets.Writer == "" || cfg.Secrets.Writer == BackendVault {
			return nil, errVaultUnported("[secrets] writer")
		}
		if cfg.Secrets.ImportFrom == "vault" {
			return nil, errVaultUnported("[secrets] import_from")
		}
	} else if credentialStore == "vault" {
		return nil, errVaultUnported("the vault credential store (no [secrets] section)")
	}

	localOverrides, closers, err := localCredentialReaders(ctx, cfg)
	closeAll := func() {
		for _, c := range closers {
			c()
		}
	}
	if err != nil {
		closeAll()
		return nil, err
	}

	var writer CredentialWriter
	var chain []CredentialReader
	var secretsContext *SecretsContext
	if cfg.Secrets != nil {
		if err := ValidateBackends(cfg.Secrets.Backends); err != nil {
			closeAll()
			return nil, err
		}
		for _, b := range cfg.Secrets.Backends {
			if b != BackendPostgres {
				closeAll()
				return nil, fmt.Errorf("unknown [secrets] backend %q", string(b))
			}
		}
		if cfg.Secrets.Writer != BackendPostgres {
			closeAll()
			return nil, fmt.Errorf("unknown [secrets] writer %q", string(cfg.Secrets.Writer))
		}
		if cfg.Secrets.ImportFrom != "" {
			closeAll()
			return nil, fmt.Errorf("unknown [secrets] import_from %q", cfg.Secrets.ImportFrom)
		}
		routing, err := SecretRoutingFromConfig(cfg.Secrets.Routing)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("secrets routing configuration: %w", err)
		}
		kms, err := buildKmsBackend(cfg.Secrets, routing)
		if err != nil {
			closeAll()
			return nil, err
		}
		if pool == nil {
			closeAll()
			return nil, fmt.Errorf("the postgres secrets backend requires a database pool")
		}
		pgManager := NewPostgresCredentialManager(pool, routing, kms)
		chain = append(chain, localOverrides...)
		for range cfg.Secrets.Backends {
			chain = append(chain, pgManager)
		}
		writer = pgManager
		secretsContext = &SecretsContext{Routing: routing, Kms: kms}
	} else {
		if credentialStore != "memory" {
			closeAll()
			return nil, fmt.Errorf("invalid CARBIDE_CREDENTIAL_STORE value %s: expected \"vault\" or \"memory\"", rustDebugString(credentialStore))
		}
		store := NewMemoryStore()
		// env -> file -> the configured store; nothing from [secrets]
		// applies.
		chain = append(chain, localOverrides...)
		chain = append(chain, store)
		writer = store
	}

	// Apply the local-source mutation policies once, after selecting the
	// persistent writer.
	if cfg.UfmSource == UfmSourceLocal {
		writer = NewUfmCredentialMutationBlocker(writer)
	}
	if cfg.BmcSiteWideRootSource == BmcRootSourceLocal {
		writer = NewBmcSiteWideRootV0CredentialMutationBlocker(writer)
	}
	return &Resources{
		CredentialManager: NewCredentialManagerFrom(writer, chain),
		SecretsContext:    secretsContext,
		closers:           closers,
	}, nil
}
