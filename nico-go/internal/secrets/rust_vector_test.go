package secrets

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
)

// One secrets-table envelope produced by Rust, using Core's own
// crates/kms-provider/src/crypto.rs (compiled unmodified into a small
// program with aes-gcm 0.10) the way IntegratedKmsProvider::encrypt_dek and
// encrypt_envelope call it: the DEK is wrapped under the KEK with empty
// associated data, and serde_json's bytes for the credential are encrypted
// under the DEK with the path as associated data. The KEK is the Rust tests'
// test_key(1).
const (
	rustVectorPath           = "machines/bmc/AA:BB:CC:DD:EE:FF/root"
	rustVectorJSONHex        = "7b22557365726e616d6550617373776f7264223a7b22757365726e616d65223a22726f6f74222c2270617373776f7264223a22527573743c263ee280a85c225c5c5c75303030317077227d7d"
	rustVectorEncryptedValue = "9d19229c9e3a1ea4334e8c810ecade4c0a48ffaf992f488397f97bf416582f069f4cca6c5b8541f561671b3ca7500972aa7a0757a4cb7da006a867d2291d64772e27baf09fbe83a66a9452dcd99fb3e2de88dc6561b8eb31b094b2fa"
	rustVectorNonce          = "742384d9e0a1ebf657daddcf"
	rustVectorEncryptedDek   = "4d1a4b16dbbcdd383d5e1e28af7b2ad43698033afaffd974e5e48cd9def231626a8d254efe5e1fbb144359a8bed5e1da"
	rustVectorDekNonce       = "a753527983df9e5891d95c30"
)

// The credential the Rust program serialized: its password exercises the
// characters serde_json and encoding/json escape differently.
var rustVectorCredentials = NewCredentials("root", "Rust<&> \"\\\x01pw")

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRustProducedEnvelope(t *testing.T) {
	ctx := context.Background()
	wantJSON := mustHex(t, rustVectorJSONHex)

	// The Go encoder writes the same bytes serde_json wrote.
	if got := rustVectorCredentials.SerdeJSON(); !bytes.Equal(got, wantJSON) {
		t.Errorf("SerdeJSON = %s, Rust wrote %s", got, wantJSON)
	}

	// Unwrap the DEK and decrypt the value as decrypt_row does.
	kms := NewIntegratedKmsProvider(map[string][32]byte{"k1": makeTestKey(1)})
	dek, err := kms.DecryptDek(ctx, "k1", EncryptedDek{
		Ciphertext: mustHex(t, rustVectorEncryptedDek),
		Nonce:      mustHex(t, rustVectorDekNonce),
	})
	if err != nil {
		t.Fatalf("unwrap Rust DEK: %v", err)
	}
	plaintext, err := KmsDecrypt(&dek, mustHex(t, rustVectorNonce), mustHex(t, rustVectorEncryptedValue), []byte(rustVectorPath))
	if err != nil {
		t.Fatalf("decrypt Rust value: %v", err)
	}
	if !bytes.Equal(plaintext, wantJSON) {
		t.Errorf("plaintext = %s", plaintext)
	}
	var creds Credentials
	if err := json.Unmarshal(plaintext, &creds); err != nil || creds != rustVectorCredentials {
		t.Errorf("credentials = %#v %v", creds, err)
	}
	// The path is bound: another path does not decrypt.
	if _, err := KmsDecrypt(&dek, mustHex(t, rustVectorNonce), mustHex(t, rustVectorEncryptedValue), []byte("machines/bmc/AA:BB:CC:DD:EE:00/root")); err == nil {
		t.Error("Rust value decrypted under another path")
	}
}

// A row written by Rust reads through the Go Postgres manager.
func TestPostgresReadsRustProducedRow(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	mgr := pgManager(t)
	key := BmcCredentials{BmcRoot{BmcMacAddress: nettype.MAC{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}}}
	if key.ToKeyStr() != rustVectorPath {
		t.Fatalf("path = %q", key.ToKeyStr())
	}
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatal(err)
	}
	_, err := pool.ExecContext(ctx, `INSERT INTO secrets
         (secret_id, path, encrypted_value, nonce, kek_id, encrypted_dek, dek_nonce)
         VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6)`,
		rustVectorPath, mustHex(t, rustVectorEncryptedValue), mustHex(t, rustVectorNonce), "k1",
		mustHex(t, rustVectorEncryptedDek), mustHex(t, rustVectorDekNonce))
	if err != nil {
		t.Fatal(err)
	}
	got, err := mgr.GetCredentials(ctx, key)
	if err != nil || got == nil || *got != rustVectorCredentials {
		t.Fatalf("read of the Rust row = %v %v", got, err)
	}
	if err := mgr.DeleteCredentials(ctx, key); err != nil {
		t.Fatal(err)
	}
}
