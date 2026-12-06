package secrets

import (
	"context"
	"sync"
)

// Port of crates/secrets/src/memory_credentials.rs.

// MemoryCredentialStore is an in-memory credential store that implements
// both reading and writing. Credentials are held in process memory and lost
// when the process exits.
type MemoryCredentialStore struct {
	mu    sync.RWMutex
	store map[string]Credentials
}

// NewMemoryStore returns an empty in-memory credential store.
func NewMemoryStore() *MemoryCredentialStore {
	return &MemoryCredentialStore{store: map[string]Credentials{}}
}

func (m *MemoryCredentialStore) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if c, ok := m.store[key.ToKeyStr()]; ok {
		return &c, nil
	}
	return nil, nil
}

func (m *MemoryCredentialStore) GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return m.GetCredentials(ctx, key)
}

func (m *MemoryCredentialStore) SetCredentials(_ context.Context, key CredentialKey, credentials Credentials) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store[key.ToKeyStr()] = credentials
	return nil
}

func (m *MemoryCredentialStore) CreateCredentials(_ context.Context, key CredentialKey, credentials Credentials) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	keyStr := key.ToKeyStr()
	if _, ok := m.store[keyStr]; ok {
		return genericf("credential already exists at %s", keyStr)
	}
	m.store[keyStr] = credentials
	return nil
}

func (m *MemoryCredentialStore) DeleteCredentials(_ context.Context, key CredentialKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.store, key.ToKeyStr())
	return nil
}
