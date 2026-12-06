package secrets

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"sync"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
)

// These tests run the Postgres secrets backend against Core's real schema.
// Set NICO_GO_TEST_DATABASE_URL (and NICO_GO_MIGRATIONS_DIR) as for
// internal/core; they are skipped otherwise. All tests share one migrated
// database with a random name, so each uses its own credential paths.

var (
	pgOnce sync.Once
	pgPool *sql.DB
	pgName string
	pgErr  error
)

func testPool(t *testing.T) *sql.DB {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	pgOnce.Do(func() {
		ctx := context.Background()
		admin, err := db.Open(ctx, base, 1)
		if err != nil {
			pgErr = err
			return
		}
		defer admin.Close()
		var suffix [6]byte
		_, _ = rand.Read(suffix[:])
		pgName = "nico_go_secrets_" + hex.EncodeToString(suffix[:])
		if _, pgErr = admin.ExecContext(ctx, "CREATE DATABASE "+pgName); pgErr != nil {
			return
		}
		u, err := url.Parse(base)
		if err != nil {
			pgErr = err
			return
		}
		u.Path = "/" + pgName
		pool, err := db.Open(ctx, u.String(), 8)
		if err != nil {
			pgErr = err
			return
		}
		dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
		if dir == "" {
			dir = "../../../crates/api-db/migrations"
		}
		if _, pgErr = db.Migrate(ctx, pool, dir); pgErr != nil {
			return
		}
		pgPool = pool
	})
	if pgErr != nil {
		t.Fatal(pgErr)
	}
	t.Logf("test database: %s", pgName)
	return pgPool
}

func kmsWithKeys(keys map[string]byte) KmsBackend {
	m := map[string][32]byte{}
	for id, seed := range keys {
		m[id] = makeTestKey(seed)
	}
	return NewIntegratedKmsProvider(m)
}

func catchAllRouting(kekID string) *SecretRouting {
	return NewSecretRouting([][2]string{{"/", kekID}})
}

func pgManager(t *testing.T) *PostgresCredentialManager {
	return NewPostgresCredentialManager(testPool(t), catchAllRouting("k1"), kmsWithKeys(map[string]byte{"k1": 1}))
}

func countRows(t *testing.T, pool *sql.DB, path string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow("SELECT count(*) FROM secrets WHERE path = $1", path).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Rust: set_get_round_trip_and_journal_latest_wins.
func TestPostgresSetGetRoundTripAndJournalLatestWins(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-roundtrip"}

	if got, err := mgr.GetCredentials(ctx, key); err != nil || got != nil {
		t.Fatalf("missing = %v %v", got, err)
	}
	if err := mgr.SetCredentials(ctx, key, cred("admin", "first")); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetCredentials(ctx, key, cred("admin", "second")); err != nil {
		t.Fatal(err)
	}
	got, err := mgr.GetCredentials(ctx, key)
	if err != nil || got == nil || *got != cred("admin", "second") {
		t.Fatalf("current = %v %v", got, err)
	}
	if got, err := mgr.GetCredentialsFromWriter(ctx, key); err != nil || got == nil || *got != cred("admin", "second") {
		t.Fatalf("writer read = %v %v", got, err)
	}
	history, err := mgr.GetHistory(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Credentials != cred("admin", "second") || history[1].Credentials != cred("admin", "first") {
		t.Fatalf("history = %v", history)
	}
	if history[0].Seq <= history[1].Seq || history[0].KekID != "k1" || history[0].Path != "ufm/pg-roundtrip/auth" ||
		len(history[0].SecretID) != 36 || history[0].CreatedAt.IsZero() {
		t.Errorf("history entry = %+v", history[0])
	}
}

// The stored row is envelope-encrypted as Core writes it: a 12-byte nonce,
// the credential JSON plus a 16-byte tag, the DEK wrapped under the KEK with
// its own 12-byte nonce, and the path as associated data.
func TestPostgresStoredRowIsCoreEnvelope(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	mgr := pgManager(t)
	key := BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}
	path := "machines/bmc/AA:BB:CC:DD:EE:FF/root"
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetCredentials(ctx, key, cred("root", "Bmc-Root-Pw-0001!")); err != nil {
		t.Fatal(err)
	}
	var encryptedValue, nonce, encryptedDek, dekNonce []byte
	var kekID string
	err := pool.QueryRow("SELECT encrypted_value, nonce, kek_id, encrypted_dek, dek_nonce FROM secrets WHERE path = $1", path).
		Scan(&encryptedValue, &nonce, &kekID, &encryptedDek, &dekNonce)
	if err != nil {
		t.Fatal(err)
	}
	plaintextJSON := `{"UsernamePassword":{"username":"root","password":"Bmc-Root-Pw-0001!"}}`
	if kekID != "k1" || len(nonce) != 12 || len(dekNonce) != 12 || len(encryptedDek) != 32+16 || len(encryptedValue) != len(plaintextJSON)+16 {
		t.Fatalf("row shape: kek %q nonce %d dek_nonce %d encrypted_dek %d encrypted_value %d",
			kekID, len(nonce), len(dekNonce), len(encryptedDek), len(encryptedValue))
	}
	// Decrypt by hand with the KEK, following Core's decrypt_row.
	kek := makeTestKey(1)
	dekBytes, err := KmsDecrypt(&kek, dekNonce, encryptedDek, nil)
	if err != nil {
		t.Fatal(err)
	}
	var dek [32]byte
	copy(dek[:], dekBytes)
	plaintext, err := KmsDecrypt(&dek, nonce, encryptedValue, []byte(path))
	if err != nil {
		t.Fatal(err)
	}
	if string(plaintext) != plaintextJSON {
		t.Errorf("stored plaintext = %s", plaintext)
	}
}

// Rust: create_fails_when_credential_exists.
func TestPostgresCreateFailsWhenCredentialExists(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-create"}
	if err := mgr.CreateCredentials(ctx, key, cred("admin", "original")); err != nil {
		t.Fatal(err)
	}
	err := mgr.CreateCredentials(ctx, key, cred("admin", "usurper"))
	if err == nil {
		t.Fatal("second create succeeded")
	}
	if kind, ok := KindOf(err); !ok || kind != GenericError {
		t.Errorf("kind = %v", kind)
	}
	var pg *PgSecretsError
	if !errors.As(err, &pg) || pg.Kind != PgAlreadyExists || pg.Msg != key.ToKeyStr() || !IsAlreadyExists(err) {
		t.Fatalf("err = %v", err)
	}
	if want := "Secrets operation failed: credential already exists for path: ufm/pg-create/auth"; err.Error() != want {
		t.Errorf("message = %q", err.Error())
	}
	if got, _ := mgr.GetCredentials(ctx, key); got == nil || *got != cred("admin", "original") {
		t.Fatalf("current = %v", got)
	}
	if n := countRows(t, testPool(t), key.ToKeyStr()); n != 1 {
		t.Errorf("%d rows after rejected create", n)
	}
}

// Concurrent creates of one path: exactly one wins (the advisory lock
// serializes the check-then-insert).
func TestPostgresConcurrentCreateHasOneWinner(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-race"}
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = mgr.CreateCredentials(ctx, key, cred("admin", "p"))
		}(i)
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !IsAlreadyExists(err):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if won != 1 || countRows(t, testPool(t), key.ToKeyStr()) != 1 {
		t.Errorf("%d creates won, %d rows", won, countRows(t, testPool(t), key.ToKeyStr()))
	}
}

// Rust: delete_removes_all_journal_entries and
// ufm_credential_can_be_set_after_delete.
func TestPostgresDeleteRemovesAllJournalEntries(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-delete"}
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatalf("delete of a missing path: %v", err)
	}
	_ = mgr.SetCredentials(ctx, key, cred("admin", "one"))
	_ = mgr.SetCredentials(ctx, key, cred("admin", "two"))
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.GetCredentials(ctx, key); err != nil || got != nil {
		t.Fatalf("after delete = %v %v", got, err)
	}
	if n := countRows(t, testPool(t), key.ToKeyStr()); n != 0 {
		t.Errorf("%d rows after delete", n)
	}
	if err := mgr.CreateCredentials(ctx, key, cred("admin", "three")); err != nil {
		t.Fatalf("create after delete: %v", err)
	}
	if got, _ := mgr.GetCredentials(ctx, key); got == nil || *got != cred("admin", "three") {
		t.Fatalf("after re-create = %v", got)
	}
}

// Rust: delete_by_id_restores_previous_credential.
func TestPostgresDeleteByIDRestoresPreviousCredential(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-delete-by-id"}
	_ = mgr.SetCredentials(ctx, key, cred("admin", "old"))
	_ = mgr.SetCredentials(ctx, key, cred("admin", "new"))
	history, err := mgr.GetHistory(ctx, key)
	if err != nil || len(history) != 2 {
		t.Fatalf("history = %v %v", history, err)
	}
	deleted, err := mgr.DeleteByID(ctx, history[0].SecretID)
	if err != nil || !deleted {
		t.Fatalf("delete by id = %v %v", deleted, err)
	}
	if got, _ := mgr.GetCredentials(ctx, key); got == nil || *got != cred("admin", "old") {
		t.Fatalf("after delete by id = %v", got)
	}
	if deleted, err := mgr.DeleteByID(ctx, history[0].SecretID); err != nil || deleted {
		t.Errorf("second delete by id = %v %v", deleted, err)
	}
}

// Rust: empty_password_reads_as_none.
func TestPostgresEmptyPasswordReadsAsNone(t *testing.T) {
	ctx := context.Background()
	mgr := pgManager(t)
	key := UfmAuth{Fabric: "pg-tombstone"}
	_ = mgr.SetCredentials(ctx, key, cred("admin", "live"))
	if err := mgr.SetCredentials(ctx, key, cred("admin", "")); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.GetCredentials(ctx, key); err != nil || got != nil {
		t.Fatalf("tombstone read = %v %v", got, err)
	}
	if history, _ := mgr.GetHistory(ctx, key); len(history) != 2 {
		t.Errorf("history has %d entries", len(history))
	}
	// The path still has entries, so a create is rejected.
	if err := mgr.CreateCredentials(ctx, key, cred("admin", "x")); !IsAlreadyExists(err) {
		t.Errorf("create over a tombstone = %v", err)
	}
}

// Rust: ciphertext_copied_to_another_path_does_not_decrypt.
func TestPostgresCiphertextCopiedToAnotherPathDoesNotDecrypt(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	mgr := pgManager(t)
	keyA := UfmAuth{Fabric: "pg-fab-a"}
	keyB := UfmAuth{Fabric: "pg-fab-b"}
	if err := mgr.SetCredentials(ctx, keyA, cred("admin", "a-secret")); err != nil {
		t.Fatal(err)
	}
	_, err := pool.ExecContext(ctx, `INSERT INTO secrets
             (secret_id, path, encrypted_value, nonce, kek_id, encrypted_dek, dek_nonce)
         SELECT gen_random_uuid(), $2, encrypted_value, nonce, kek_id, encrypted_dek, dek_nonce
         FROM secrets WHERE path = $1`, keyA.ToKeyStr(), keyB.ToKeyStr())
	if err != nil {
		t.Fatal(err)
	}
	stolen, err := mgr.GetCredentials(ctx, keyB)
	if err == nil {
		t.Fatalf("transplanted ciphertext decrypted: %v", stolen)
	}
	var pg *PgSecretsError
	if !errors.As(err, &pg) || pg.Kind != PgKms {
		t.Errorf("err = %v", err)
	}
}

// Routing picks the KEK for writes; reads use the KEK the row records, so a
// row stays readable after routing moves to another key, and a manager
// without the row's key cannot read it.
func TestPostgresRoutingAndKekSelection(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	kms := kmsWithKeys(map[string]byte{"default-key": 1, "bmc-key": 2})
	routed := NewPostgresCredentialManager(pool,
		NewSecretRouting([][2]string{{"/", "default-key"}, {"machines/bmc", "bmc-key"}}), kms)
	bmcKey := BmcCredentials{BmcForgeAdmin{BmcMacAddress: testMAC}}
	ufmKey := UfmAuth{Fabric: "pg-routing"}
	_ = routed.DeleteCredentials(ctx, bmcKey)
	if err := routed.SetCredentials(ctx, bmcKey, cred("forge", "bmc")); err != nil {
		t.Fatal(err)
	}
	if err := routed.SetCredentials(ctx, ufmKey, cred("ufm", "ufm")); err != nil {
		t.Fatal(err)
	}
	kekOf := func(key CredentialKey) string {
		h, err := routed.GetHistory(ctx, key)
		if err != nil || len(h) == 0 {
			t.Fatalf("history: %v", err)
		}
		return h[0].KekID
	}
	if kekOf(bmcKey) != "bmc-key" || kekOf(ufmKey) != "default-key" {
		t.Errorf("keks = %s, %s", kekOf(bmcKey), kekOf(ufmKey))
	}
	// Routing now sends everything to default-key; the bmc-key row still reads.
	moved := NewPostgresCredentialManager(pool, catchAllRouting("default-key"), kms)
	if got, err := moved.GetCredentials(ctx, bmcKey); err != nil || got == nil || *got != cred("forge", "bmc") {
		t.Fatalf("read after routing change = %v %v", got, err)
	}
	// A manager whose KMS lacks bmc-key fails instead of returning nothing.
	without := NewPostgresCredentialManager(pool, catchAllRouting("default-key"), kmsWithKeys(map[string]byte{"default-key": 1}))
	if _, err := without.GetCredentials(ctx, bmcKey); err == nil {
		t.Error("read without the row's KEK succeeded")
	}
	// An unrouted path fails the write with the routing error.
	partial := NewPostgresCredentialManager(pool, NewSecretRouting([][2]string{{"machines/bmc", "bmc-key"}}), kms)
	err := partial.SetCredentials(ctx, ufmKey, cred("ufm", "x"))
	var pg *PgSecretsError
	if !errors.As(err, &pg) || pg.Kind != PgRoutingConfig {
		t.Errorf("unrouted write error = %v", err)
	}
}

// The backend selection wires the Postgres manager as reader and writer, and
// credentials written through it are read back through the chain.
func TestNewCredentialManagerPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	k := makeTestKey(7)
	value := base64.StdEncoding.EncodeToString(k[:])
	cfg := Config{Secrets: &SecretsConfig{
		Kms: KmsConfig{Active: "local", Providers: map[string]KmsProviderConfig{
			"local": {Type: "integrated", Keys: map[string]KeySource{"site-key": {Value: &value}}},
		}},
		Routing:  map[string]string{"/": "site-key"},
		Backends: []CredentialBackend{BackendPostgres},
		Writer:   BackendPostgres,
	}}
	res, err := NewCredentialManager(ctx, cfg, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if res.SecretsContext == nil || !res.SecretsContext.Kms.CanDecryptKek("site-key") {
		t.Error("secrets context missing")
	}
	mgr := res.CredentialManager
	rootV0 := BmcCredentials{SiteWideRoot{}}
	_ = mgr.DeleteCredentials(ctx, rootV0)
	if got, err := mgr.GetCredentials(ctx, rootV0); err != nil || got != nil {
		t.Fatalf("empty = %v %v", got, err)
	}
	if err := mgr.CreateCredentials(ctx, rootV0, cred("root", "Site-Wide-Pw-0001!")); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.GetCredentials(ctx, rootV0); err != nil || got == nil || *got != cred("root", "Site-Wide-Pw-0001!") {
		t.Fatalf("read = %v %v", got, err)
	}
	if err := mgr.CreateCredentials(ctx, rootV0, cred("root", "x")); !IsAlreadyExists(err) {
		t.Errorf("second create = %v", err)
	}
	if n := countRows(t, pool, "machines/bmc/site/root"); n != 1 {
		t.Errorf("%d rows at machines/bmc/site/root", n)
	}
}
