package secrets

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Port of crates/kms-provider: the KmsBackend trait, its AES-256-GCM crypto,
// and the integrated and multi providers. The Transit and KMIP providers are
// not ported.

// EncryptedDek holds a wrapped data encryption key and the nonce used to
// wrap it.
type EncryptedDek struct {
	Ciphertext []byte
	Nonce      []byte
}

// KmsErrorKind mirrors the variants of `KmsError`.
type KmsErrorKind int

const (
	KmsKeyNotFound KmsErrorKind = iota
	KmsEncryptionFailed
	KmsDecryptionFailed
	KmsOther
)

// KmsError mirrors Rust's `KmsError`.
type KmsError struct {
	Kind KmsErrorKind
	Msg  string
}

func (e *KmsError) Error() string {
	switch e.Kind {
	case KmsKeyNotFound:
		return "key not found: " + e.Msg
	case KmsEncryptionFailed:
		return "encryption failed: " + e.Msg
	case KmsDecryptionFailed:
		return "decryption failed: " + e.Msg
	}
	return e.Msg
}

// KmsBackend abstracts key encryption key operations for envelope
// encryption.
type KmsBackend interface {
	// EncryptDek wraps a DEK using the KEK identified by kekID.
	EncryptDek(ctx context.Context, kekID string, dek *[32]byte) (EncryptedDek, error)
	// DecryptDek unwraps an encrypted DEK using the KEK identified by kekID.
	DecryptDek(ctx context.Context, kekID string, encrypted EncryptedDek) ([32]byte, error)
	// CanDecryptKek reports whether this backend can decrypt DEKs wrapped by
	// the given kekID.
	CanDecryptKek(kekID string) bool
	// KekIDs returns every kek_id this backend answers for.
	KekIDs() []string
	// GenerateAndWrapDek generates a new DEK and wraps it.
	GenerateAndWrapDek(ctx context.Context, kekID string) ([32]byte, EncryptedDek, error)
}

// generateAndWrapDek is the trait's default `generate_and_wrap_dek`: generate
// locally and delegate to EncryptDek.
func generateAndWrapDek(ctx context.Context, backend KmsBackend, kekID string) ([32]byte, EncryptedDek, error) {
	var dek [32]byte
	if _, err := rand.Read(dek[:]); err != nil {
		return dek, EncryptedDek{}, err
	}
	wrapped, err := backend.EncryptDek(ctx, kekID, &dek)
	if err != nil {
		return [32]byte{}, EncryptedDek{}, err
	}
	return dek, wrapped, nil
}

const kmsNonceLen = 12

// KmsEncrypt encrypts plaintext with AES-256-GCM under a random 12-byte
// nonce, binding aad into the authentication tag. It returns the ciphertext
// (with the 16-byte tag appended) and the nonce
// (Rust: carbide_kms_provider::crypto::encrypt).
func KmsEncrypt(key *[32]byte, plaintext, aad []byte) (ciphertext, nonce []byte, err error) {
	aead, err := newAes256Gcm(key)
	if err != nil {
		return nil, nil, &KmsError{Kind: KmsEncryptionFailed, Msg: "AES-256-GCM encryption failed"}
	}
	nonce = make([]byte, kmsNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return aead.Seal(nil, nonce, plaintext, aad), nonce, nil
}

// KmsDecrypt decrypts AES-256-GCM ciphertext. The key, nonce and aad must
// all match what KmsEncrypt was given
// (Rust: carbide_kms_provider::crypto::decrypt).
func KmsDecrypt(key *[32]byte, nonce, ciphertext, aad []byte) ([]byte, error) {
	if len(nonce) != kmsNonceLen {
		return nil, &KmsError{Kind: KmsDecryptionFailed, Msg: fmt.Sprintf(
			"invalid nonce length: expected %d bytes, got %d", kmsNonceLen, len(nonce))}
	}
	aead, err := newAes256Gcm(key)
	if err != nil {
		return nil, &KmsError{Kind: KmsDecryptionFailed, Msg: "AES-256-GCM decryption failed"}
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, &KmsError{Kind: KmsDecryptionFailed, Msg: "AES-256-GCM decryption failed"}
	}
	return plaintext, nil
}

// KeySource says where to load a base64-encoded 256-bit key from. Exactly
// one of Env, File or Value is used, tried in that order like the untagged
// Rust enum.
type KeySource struct {
	// Env names an environment variable holding the key.
	Env *string `json:"env,omitempty"`
	// File is the path of a file holding the key.
	File *string `json:"file,omitempty"`
	// Value is the base64-encoded key inlined in config.
	Value *string `json:"value,omitempty"`
}

func decodeKmsKey(encoded string) ([32]byte, error) {
	var key [32]byte
	raw, err := strictStdBase64Decode(strings.TrimSpace(encoded))
	if err != nil {
		return key, &KmsError{Kind: KmsOther, Msg: fmt.Sprintf("invalid base64 key: %v", err)}
	}
	if len(raw) != 32 {
		return key, &KmsError{Kind: KmsOther, Msg: fmt.Sprintf("invalid key length: expected 32 bytes, got %d", len(raw))}
	}
	copy(key[:], raw)
	return key, nil
}

func resolveKeySource(source KeySource) ([32]byte, error) {
	switch {
	case source.Env != nil:
		val, ok := os.LookupEnv(*source.Env)
		if !ok {
			return [32]byte{}, &KmsError{Kind: KmsOther, Msg: fmt.Sprintf("environment variable %s not set", rustDebugString(*source.Env))}
		}
		return decodeKmsKey(val)
	case source.File != nil:
		val, err := os.ReadFile(*source.File)
		if err != nil {
			return [32]byte{}, &KmsError{Kind: KmsOther, Msg: fmt.Sprintf("failed to read key file %s: %v", rustDebugString(*source.File), err)}
		}
		return decodeKmsKey(string(val))
	case source.Value != nil:
		return decodeKmsKey(*source.Value)
	}
	return [32]byte{}, &KmsError{Kind: KmsOther, Msg: "key source names no env, file or value"}
}

// IntegratedKmsProvider implements KmsBackend with local key material,
// configured as an explicit kek_id to key mapping.
type IntegratedKmsProvider struct {
	keys map[string][32]byte
}

// NewIntegratedKmsProviderFromConfig builds a provider from a map of kek_id
// to key source (Rust: IntegratedKmsProvider::from_config).
func NewIntegratedKmsProviderFromConfig(keyMap map[string]KeySource) (*IntegratedKmsProvider, error) {
	if len(keyMap) == 0 {
		return nil, &KmsError{Kind: KmsOther, Msg: "no KMS keys configured"}
	}
	keys := make(map[string][32]byte, len(keyMap))
	for kekID, source := range keyMap {
		key, err := resolveKeySource(source)
		if err != nil {
			return nil, err
		}
		keys[kekID] = key
	}
	return &IntegratedKmsProvider{keys: keys}, nil
}

// NewIntegratedKmsProvider creates a provider from pre-loaded keys
// (Rust: IntegratedKmsProvider::new).
func NewIntegratedKmsProvider(keys map[string][32]byte) *IntegratedKmsProvider {
	copied := make(map[string][32]byte, len(keys))
	for k, v := range keys {
		copied[k] = v
	}
	return &IntegratedKmsProvider{keys: copied}
}

func (p *IntegratedKmsProvider) EncryptDek(_ context.Context, kekID string, dek *[32]byte) (EncryptedDek, error) {
	kek, ok := p.keys[kekID]
	if !ok {
		return EncryptedDek{}, &KmsError{Kind: KmsKeyNotFound, Msg: kekID}
	}
	ciphertext, nonce, err := KmsEncrypt(&kek, dek[:], nil)
	if err != nil {
		return EncryptedDek{}, err
	}
	return EncryptedDek{Ciphertext: ciphertext, Nonce: nonce}, nil
}

func (p *IntegratedKmsProvider) DecryptDek(_ context.Context, kekID string, encrypted EncryptedDek) ([32]byte, error) {
	var dek [32]byte
	kek, ok := p.keys[kekID]
	if !ok {
		return dek, &KmsError{Kind: KmsKeyNotFound, Msg: kekID}
	}
	plaintext, err := KmsDecrypt(&kek, encrypted.Nonce, encrypted.Ciphertext, nil)
	if err != nil {
		return dek, err
	}
	if len(plaintext) != 32 {
		return dek, &KmsError{Kind: KmsOther, Msg: fmt.Sprintf("DEK has wrong length: %d", len(plaintext))}
	}
	copy(dek[:], plaintext)
	return dek, nil
}

func (p *IntegratedKmsProvider) CanDecryptKek(kekID string) bool {
	_, ok := p.keys[kekID]
	return ok
}

func (p *IntegratedKmsProvider) KekIDs() []string {
	ids := make([]string, 0, len(p.keys))
	for id := range p.keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (p *IntegratedKmsProvider) GenerateAndWrapDek(ctx context.Context, kekID string) ([32]byte, EncryptedDek, error) {
	return generateAndWrapDek(ctx, p, kekID)
}

// MultiKmsProvider routes KMS operations across several backends: new writes
// go to the active provider, decrypts go to the first provider that owns the
// kek_id.
type MultiKmsProvider struct {
	active    KmsBackend
	providers []KmsBackend
}

// NewMultiKmsProvider mirrors `MultiKmsProvider::new`. The active provider
// should also be in providers.
func NewMultiKmsProvider(active KmsBackend, providers []KmsBackend) *MultiKmsProvider {
	return &MultiKmsProvider{active: active, providers: providers}
}

func (m *MultiKmsProvider) EncryptDek(ctx context.Context, kekID string, dek *[32]byte) (EncryptedDek, error) {
	return m.active.EncryptDek(ctx, kekID, dek)
}

func (m *MultiKmsProvider) DecryptDek(ctx context.Context, kekID string, encrypted EncryptedDek) ([32]byte, error) {
	for _, p := range m.providers {
		if p.CanDecryptKek(kekID) {
			return p.DecryptDek(ctx, kekID, encrypted)
		}
	}
	return [32]byte{}, &KmsError{Kind: KmsKeyNotFound, Msg: fmt.Sprintf("no KMS provider found for kek_id %s", rustDebugString(kekID))}
}

func (m *MultiKmsProvider) CanDecryptKek(kekID string) bool {
	for _, p := range m.providers {
		if p.CanDecryptKek(kekID) {
			return true
		}
	}
	return false
}

func (m *MultiKmsProvider) KekIDs() []string {
	var ids []string
	for _, p := range m.providers {
		ids = append(ids, p.KekIDs()...)
	}
	return ids
}

func (m *MultiKmsProvider) GenerateAndWrapDek(ctx context.Context, kekID string) ([32]byte, EncryptedDek, error) {
	return m.active.GenerateAndWrapDek(ctx, kekID)
}
