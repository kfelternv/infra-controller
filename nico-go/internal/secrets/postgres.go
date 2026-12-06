package secrets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// Port of crates/api-core/src/secrets/mod.rs (PostgresCredentialManager) and
// the queries of crates/api-db/src/secrets.rs it uses.
//
// Values are envelope-encrypted: every write generates a new data encryption
// key (DEK), encrypts the credential JSON with it using the path as
// associated data, and asks the KMS backend to wrap the DEK under a key
// encryption key (KEK). The row records which KEK wrapped it.
//
// Reads return the newest journal entry for a path (ordered by the
// database-assigned `seq`), and an entry whose password is empty reads as no
// credential at all.

// PgSecretsErrorKind mirrors the variants of `PgSecretsError`.
type PgSecretsErrorKind int

const (
	PgDatabase PgSecretsErrorKind = iota
	PgRoutingConfig
	PgAlreadyExists
	PgSerialization
	PgKms
)

// PgSecretsError mirrors Rust's `PgSecretsError`. Store methods return it
// wrapped in a GenericError *Error; reach it with errors.As.
type PgSecretsError struct {
	Kind PgSecretsErrorKind
	// Msg is the routing message or, for AlreadyExists, the path.
	Msg string
	// Err is the underlying database, serialization or KMS error.
	Err error
}

func (e *PgSecretsError) Error() string {
	switch e.Kind {
	case PgDatabase:
		return fmt.Sprintf("database error: %v", e.Err)
	case PgRoutingConfig:
		return "routing configuration error: " + e.Msg
	case PgAlreadyExists:
		return "credential already exists for path: " + e.Msg
	case PgSerialization:
		return fmt.Sprintf("serialization error: %v", e.Err)
	}
	return fmt.Sprintf("KMS error: %v", e.Err)
}

func (e *PgSecretsError) Unwrap() error { return e.Err }

// IsAlreadyExists reports whether err is the Postgres store's
// "credential already exists" failure of CreateCredentials.
func IsAlreadyExists(err error) bool {
	var pg *PgSecretsError
	return errors.As(err, &pg) && pg.Kind == PgAlreadyExists
}

func pgDatabaseError(query string, err error) error {
	return &PgSecretsError{Kind: PgDatabase, Err: fmt.Errorf("query %q failed: %w", query, err)}
}

func pgKmsError(err error) error {
	var pg *PgSecretsError
	if errors.As(err, &pg) {
		return err
	}
	return &PgSecretsError{Kind: PgKms, Err: err}
}

// SecretEntry is a decrypted journal entry.
type SecretEntry struct {
	// SecretID identifies this journal entry.
	SecretID string
	// Seq is the journal order: higher means written later.
	Seq int64
	// Path is the credential path.
	Path string
	// Credentials is the decrypted credential value.
	Credentials Credentials
	// KekID is the KEK that wrapped this entry's DEK.
	KekID string
	// CreatedAt is when this entry was written.
	CreatedAt time.Time
}

type secretRow struct {
	secretID       string
	seq            int64
	path           string
	encryptedValue []byte
	nonce          []byte
	kekID          string
	createdAt      time.Time
	encryptedDek   []byte
	dekNonce       []byte
}

const secretRowColumns = "secret_id::text, seq, path, encrypted_value, nonce, kek_id, created_at, encrypted_dek, dek_nonce"

func scanSecretRow(scan func(dest ...any) error) (secretRow, error) {
	var row secretRow
	err := scan(&row.secretID, &row.seq, &row.path, &row.encryptedValue, &row.nonce, &row.kekID,
		&row.createdAt, &row.encryptedDek, &row.dekNonce)
	return row, err
}

// PostgresCredentialManager is the CredentialManager backed by the Postgres
// `secrets` journal. Reads return the newest entry for a path; writes
// append; delete removes the path's whole history.
type PostgresCredentialManager struct {
	pool    *sql.DB
	routing *SecretRouting
	kms     KmsBackend
}

// NewPostgresCredentialManager mirrors `PostgresCredentialManager::new`
// without the metrics instrumentation.
func NewPostgresCredentialManager(pool *sql.DB, routing *SecretRouting, kms KmsBackend) *PostgresCredentialManager {
	return &PostgresCredentialManager{pool: pool, routing: routing, kms: kms}
}

// decryptRow unwraps the row's DEK through the KMS, then decrypts the value
// with the row's path as associated data.
func (m *PostgresCredentialManager) decryptRow(ctx context.Context, row secretRow) (SecretEntry, error) {
	dek, err := m.kms.DecryptDek(ctx, row.kekID, EncryptedDek{Ciphertext: row.encryptedDek, Nonce: row.dekNonce})
	if err != nil {
		return SecretEntry{}, pgKmsError(err)
	}
	plaintext, err := KmsDecrypt(&dek, row.nonce, row.encryptedValue, []byte(row.path))
	if err != nil {
		return SecretEntry{}, pgKmsError(err)
	}
	var credentials Credentials
	if err := json.Unmarshal(plaintext, &credentials); err != nil {
		return SecretEntry{}, &PgSecretsError{Kind: PgSerialization, Err: err}
	}
	return SecretEntry{
		SecretID:    row.secretID,
		Seq:         row.seq,
		Path:        row.path,
		Credentials: credentials,
		KekID:       row.kekID,
		CreatedAt:   row.createdAt,
	}, nil
}

// encryptedEnvelope holds the columns produced by one envelope encryption.
type encryptedEnvelope struct {
	encryptedValue []byte
	nonce          []byte
	encryptedDek   []byte
	dekNonce       []byte
	kekID          string
}

// encryptEnvelope routes to the active KEK, generates and wraps a new DEK,
// and encrypts the value with the path as associated data.
func encryptEnvelope(ctx context.Context, routing *SecretRouting, kms KmsBackend, path string, data []byte) (encryptedEnvelope, error) {
	kekID, err := routing.ActiveKekForPath(path)
	if err != nil {
		return encryptedEnvelope{}, err
	}
	dek, wrapped, err := kms.GenerateAndWrapDek(ctx, kekID)
	if err != nil {
		return encryptedEnvelope{}, pgKmsError(err)
	}
	encryptedValue, nonce, err := KmsEncrypt(&dek, data, []byte(path))
	if err != nil {
		return encryptedEnvelope{}, pgKmsError(err)
	}
	return encryptedEnvelope{
		encryptedValue: encryptedValue,
		nonce:          nonce,
		encryptedDek:   wrapped.Ciphertext,
		dekNonce:       wrapped.Nonce,
		kekID:          kekID,
	}, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// insertSecret appends a new journal entry (Rust: db::secrets::insert).
func insertSecret(ctx context.Context, db execer, path string, env encryptedEnvelope) error {
	const q = `INSERT INTO secrets
         (secret_id, path, encrypted_value, nonce,
          kek_id, encrypted_dek, dek_nonce)
         VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)`
	_, err := db.ExecContext(ctx, q, nettype.NewUUID(), path, nonNil(env.encryptedValue), nonNil(env.nonce),
		env.kekID, nonNil(env.encryptedDek), nonNil(env.dekNonce))
	if err != nil {
		return pgDatabaseError(q, err)
	}
	return nil
}

// lockPathAdvisory takes the transaction-scoped advisory lock for path
// (Rust: db::secrets::lock_path_advisory).
func lockPathAdvisory(ctx context.Context, tx *sql.Tx, path string) error {
	const q = "SELECT pg_advisory_xact_lock(hashtextextended('secrets:' || $1, 0))"
	if _, err := tx.ExecContext(ctx, q, path); err != nil {
		return pgDatabaseError(q, err)
	}
	return nil
}

// lockPath serializes a check-then-write for one path: the advisory lock
// first, then a ROW EXCLUSIVE table lock so the existence check is ordered
// against a bulk writer (Rust: db::secrets::lock_path).
func lockPath(ctx context.Context, tx *sql.Tx, path string) error {
	if err := lockPathAdvisory(ctx, tx, path); err != nil {
		return err
	}
	const q = "LOCK TABLE secrets IN ROW EXCLUSIVE MODE"
	if _, err := tx.ExecContext(ctx, q); err != nil {
		return pgDatabaseError(q, err)
	}
	return nil
}

func (m *PostgresCredentialManager) getLatest(ctx context.Context, path string) (*secretRow, error) {
	const q = "SELECT " + secretRowColumns + " FROM secrets WHERE path = $1 ORDER BY seq DESC LIMIT 1"
	row, err := scanSecretRow(m.pool.QueryRowContext(ctx, q, path).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, pgDatabaseError(q, err)
	}
	return &row, nil
}

func (m *PostgresCredentialManager) GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error) {
	path := key.ToKeyStr()
	row, err := m.getLatest(ctx, path)
	if err != nil {
		return nil, generic(err)
	}
	if row == nil {
		return nil, nil
	}
	entry, err := m.decryptRow(ctx, *row)
	if err != nil {
		return nil, generic(err)
	}
	// An empty password reads as no credential at all. The site-wide BMC
	// delete flow "deletes" by writing an empty-password tombstone, and its
	// consumers depend on getting None back.
	if entry.Credentials.Password == "" {
		return nil, nil
	}
	return &entry.Credentials, nil
}

func (m *PostgresCredentialManager) GetCredentialsFromWriter(ctx context.Context, key CredentialKey) (*Credentials, error) {
	return m.GetCredentials(ctx, key)
}

func (m *PostgresCredentialManager) SetCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	path := key.ToKeyStr()
	jsonBytes, err := credentials.MarshalJSON()
	if err != nil {
		return generic(&PgSecretsError{Kind: PgSerialization, Err: err})
	}
	envelope, err := encryptEnvelope(ctx, m.routing, m.kms, path, jsonBytes)
	if err != nil {
		return generic(err)
	}
	// Without the path lock, CreateCredentials could check for absence, let
	// this write finish, then append an entry that replaces our value.
	tx, err := m.pool.BeginTx(ctx, nil)
	if err != nil {
		return generic(pgDatabaseError("BEGIN", err))
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPathAdvisory(ctx, tx, path); err != nil {
		return generic(err)
	}
	if err := insertSecret(ctx, tx, path, envelope); err != nil {
		return generic(err)
	}
	if err := tx.Commit(); err != nil {
		return generic(pgDatabaseError("COMMIT", err))
	}
	return nil
}

func (m *PostgresCredentialManager) CreateCredentials(ctx context.Context, key CredentialKey, credentials Credentials) error {
	path := key.ToKeyStr()
	// Encrypt before the transaction opens: nothing KMS-bound belongs inside
	// a transaction that holds an advisory lock.
	jsonBytes, err := credentials.MarshalJSON()
	if err != nil {
		return generic(&PgSecretsError{Kind: PgSerialization, Err: err})
	}
	envelope, err := encryptEnvelope(ctx, m.routing, m.kms, path, jsonBytes)
	if err != nil {
		return generic(err)
	}
	// Create-only means check-then-insert: hold the path's advisory lock to
	// serialize creates and the table's write lock to order the check
	// against a bulk import (Rust: db::secrets::insert_if_missing).
	tx, err := m.pool.BeginTx(ctx, nil)
	if err != nil {
		return generic(pgDatabaseError("BEGIN", err))
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockPath(ctx, tx, path); err != nil {
		return generic(err)
	}
	const existsQ = "SELECT EXISTS(SELECT 1 FROM secrets WHERE path = $1)"
	var exists bool
	if err := tx.QueryRowContext(ctx, existsQ, path).Scan(&exists); err != nil {
		return generic(pgDatabaseError(existsQ, err))
	}
	if exists {
		return generic(&PgSecretsError{Kind: PgAlreadyExists, Msg: path})
	}
	if err := insertSecret(ctx, tx, path, envelope); err != nil {
		return generic(err)
	}
	if err := tx.Commit(); err != nil {
		return generic(pgDatabaseError("COMMIT", err))
	}
	return nil
}

func (m *PostgresCredentialManager) DeleteCredentials(ctx context.Context, key CredentialKey) error {
	const q = "DELETE FROM secrets WHERE path = $1"
	if _, err := m.pool.ExecContext(ctx, q, key.ToKeyStr()); err != nil {
		return generic(pgDatabaseError(q, err))
	}
	return nil
}

// GetHistory returns every journal entry for a credential, newest first
// (Rust: PostgresCredentialManager::get_history).
func (m *PostgresCredentialManager) GetHistory(ctx context.Context, key CredentialKey) ([]SecretEntry, error) {
	const q = "SELECT " + secretRowColumns + " FROM secrets WHERE path = $1 ORDER BY seq DESC"
	rows, err := m.pool.QueryContext(ctx, q, key.ToKeyStr())
	if err != nil {
		return nil, pgDatabaseError(q, err)
	}
	defer rows.Close()
	var scanned []secretRow
	for rows.Next() {
		row, err := scanSecretRow(rows.Scan)
		if err != nil {
			return nil, pgDatabaseError(q, err)
		}
		scanned = append(scanned, row)
	}
	if err := rows.Err(); err != nil {
		return nil, pgDatabaseError(q, err)
	}
	entries := make([]SecretEntry, 0, len(scanned))
	for _, row := range scanned {
		entry, err := m.decryptRow(ctx, row)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// DeleteByID removes one journal entry by id and reports whether a row was
// deleted. Deleting the newest entry makes the previous one current again
// (Rust: PostgresCredentialManager::delete_by_id).
func (m *PostgresCredentialManager) DeleteByID(ctx context.Context, secretID string) (bool, error) {
	const q = "DELETE FROM secrets WHERE secret_id = $1::uuid"
	result, err := m.pool.ExecContext(ctx, q, secretID)
	if err != nil {
		return false, pgDatabaseError(q, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, pgDatabaseError(q, err)
	}
	return n > 0, nil
}
