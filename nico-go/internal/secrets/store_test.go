package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func cred(user, pass string) Credentials { return NewCredentials(user, pass) }

// The Rust tests of crates/secrets/src/memory_credentials.rs.
func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	key := func(fabric string) CredentialKey { return UfmAuth{Fabric: fabric} }

	t.Run("get returns none when empty", func(t *testing.T) {
		store := NewMemoryStore()
		if got, err := store.GetCredentials(ctx, key("fabric")); err != nil || got != nil {
			t.Fatalf("got %v %v", got, err)
		}
	})
	t.Run("set and get roundtrip, set overwrites", func(t *testing.T) {
		store := NewMemoryStore()
		if err := store.SetCredentials(ctx, key("fabric"), cred("u1", "p1")); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.GetCredentials(ctx, key("fabric")); got == nil || *got != cred("u1", "p1") {
			t.Fatalf("got %v", got)
		}
		if err := store.SetCredentials(ctx, key("fabric"), cred("u2", "p2")); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.GetCredentials(ctx, key("fabric")); got == nil || *got != cred("u2", "p2") {
			t.Fatalf("got %v", got)
		}
		if got, _ := store.GetCredentialsFromWriter(ctx, key("fabric")); got == nil || *got != cred("u2", "p2") {
			t.Fatalf("writer read got %v", got)
		}
	})
	t.Run("create inserts and rejects duplicate", func(t *testing.T) {
		store := NewMemoryStore()
		if err := store.CreateCredentials(ctx, key("fabric"), cred("user", "pass")); err != nil {
			t.Fatal(err)
		}
		err := store.CreateCredentials(ctx, key("fabric"), cred("other", "other"))
		if err == nil {
			t.Fatal("duplicate create succeeded")
		}
		if want := "Secrets operation failed: credential already exists at ufm/fabric/auth"; err.Error() != want {
			t.Errorf("message = %q, want %q", err.Error(), want)
		}
		if kind, ok := KindOf(err); !ok || kind != GenericError {
			t.Errorf("kind = %v %v", kind, ok)
		}
		if got, _ := store.GetCredentials(ctx, key("fabric")); got == nil || *got != cred("user", "pass") {
			t.Fatalf("value after rejected create = %v", got)
		}
	})
	t.Run("delete removes and is idempotent", func(t *testing.T) {
		store := NewMemoryStore()
		if err := store.DeleteCredentials(ctx, key("fabric")); err != nil {
			t.Fatal(err)
		}
		_ = store.SetCredentials(ctx, key("fabric"), cred("user", "pass"))
		if err := store.DeleteCredentials(ctx, key("fabric")); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.GetCredentials(ctx, key("fabric")); got != nil {
			t.Fatalf("got %v after delete", got)
		}
	})
	t.Run("different keys are independent", func(t *testing.T) {
		store := NewMemoryStore()
		_ = store.SetCredentials(ctx, key("fabric-a"), cred("u1", "p1"))
		_ = store.SetCredentials(ctx, key("fabric-b"), cred("u2", "p2"))
		a, _ := store.GetCredentials(ctx, key("fabric-a"))
		b, _ := store.GetCredentials(ctx, key("fabric-b"))
		if a == nil || b == nil || *a != cred("u1", "p1") || *b != cred("u2", "p2") {
			t.Fatalf("a=%v b=%v", a, b)
		}
	})
	t.Run("an empty password is stored and read back", func(t *testing.T) {
		store := NewMemoryStore()
		_ = store.SetCredentials(ctx, key("fabric"), cred("u", ""))
		if got, _ := store.GetCredentials(ctx, key("fabric")); got == nil || *got != cred("u", "") {
			t.Fatalf("got %v", got)
		}
	})
}

// The Rust tests of crates/secrets/src/chained_reader.rs that do not need
// the env/file sources.
func TestChainedReader(t *testing.T) {
	ctx := context.Background()
	siteUefi := DpuUefi{SiteDefault()}

	if got, err := NewChainedCredentialReader(nil).GetCredentials(ctx, siteUefi); err != nil || got != nil {
		t.Fatalf("empty chain = %v %v", got, err)
	}

	backend := fallbackReader{cred("vault-user", "vault-pass")}
	chain := NewChainedCredentialReader([]CredentialReader{NewMemoryStore(), backend})
	if got, err := chain.GetCredentials(ctx, siteUefi); err != nil || got == nil || *got != cred("vault-user", "vault-pass") {
		t.Fatalf("fall through = %v %v", got, err)
	}

	first := NewMemoryStore()
	_ = first.SetCredentials(ctx, siteUefi, cred("first", "first"))
	chain = NewChainedCredentialReader([]CredentialReader{first, backend})
	if got, _ := chain.GetCredentials(ctx, siteUefi); got == nil || *got != cred("first", "first") {
		t.Fatalf("first match = %v", got)
	}

	t.Run("ufm backend blocker", func(t *testing.T) {
		chain := NewChainedCredentialReader([]CredentialReader{UfmBackendCredentialBlocker{}, backend})
		_, err := chain.GetCredentials(ctx, UfmAuth{Fabric: "fabric-a"})
		var se *Error
		if !errors.As(err, &se) || se.Kind != UfmCredentialReadBlocked || se.Fabric != "fabric-a" {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(err.Error(), "fabric-a") || !strings.Contains(err.Error(), UfmLocalCredentialRemediation) {
			t.Errorf("message = %q", err.Error())
		}
		if got, err := chain.GetCredentials(ctx, siteUefi); err != nil || got == nil || *got != cred("vault-user", "vault-pass") {
			t.Fatalf("non-UFM lookup = %v %v", got, err)
		}
	})
	t.Run("non ufm reader", func(t *testing.T) {
		reader := NewNonUfmCredentialReader(fallbackReader{cred("local-user", "local-password")})
		if got, err := reader.GetCredentials(ctx, UfmAuth{Fabric: "fabric-a"}); err != nil || got != nil {
			t.Fatalf("ufm = %v %v", got, err)
		}
		if got, _ := reader.GetCredentials(ctx, siteUefi); got == nil || *got != cred("local-user", "local-password") {
			t.Fatalf("non-ufm = %v", got)
		}
	})
	v0 := BmcCredentials{SiteWideRoot{}}
	v1 := BmcCredentials{SiteWideRootVersioned{Version: 1}}
	t.Run("bmc site wide root v0 backend blocker is exact", func(t *testing.T) {
		chain := NewChainedCredentialReader([]CredentialReader{BmcSiteWideRootV0BackendCredentialBlocker{}, backend})
		_, err := chain.GetCredentials(ctx, v0)
		if kind, ok := KindOf(err); !ok || kind != BmcSiteWideRootV0CredentialReadBlocked {
			t.Fatalf("err = %v", err)
		}
		want := "secrets operation failed: site-wide BMC root version 0 is absent from the configured local sources; " +
			BmcSiteWideRootV0LocalCredentialRemediation + "; " + BmcSiteWideRootV0BackendSourceRemediation
		if err.Error() != want {
			t.Errorf("message = %q", err.Error())
		}
		if got, err := chain.GetCredentials(ctx, v1); err != nil || got == nil {
			t.Fatalf("v1 = %v %v", got, err)
		}
		if got, err := chain.GetCredentials(ctx, BmcCredentials{BmcRoot{BmcMacAddress: testMAC}}); err != nil || got == nil {
			t.Fatalf("per-BMC root = %v %v", got, err)
		}
	})
	t.Run("non bmc site wide root v0 reader is exact", func(t *testing.T) {
		reader := NewNonBmcSiteWideRootV0CredentialReader(fallbackReader{cred("local-user", "local-password")})
		if got, err := reader.GetCredentials(ctx, v0); err != nil || got != nil {
			t.Fatalf("v0 = %v %v", got, err)
		}
		if got, _ := reader.GetCredentials(ctx, v1); got == nil {
			t.Fatal("v1 hidden")
		}
	})
}

func makeTestKey(seed byte) [32]byte {
	var key [32]byte
	for i := range key {
		key[i] = seed + byte(i)
	}
	return key
}

// The Rust tests of crates/kms-provider/src/crypto.rs.
func TestKmsCrypto(t *testing.T) {
	key := makeTestKey(0)
	other := makeTestKey(100)
	plaintext := []byte("hello, secrets!")

	ct, nonce, err := KmsEncrypt(&key, plaintext, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nonce) != 12 || len(ct) != len(plaintext)+16 {
		t.Fatalf("nonce %d bytes, ciphertext %d bytes", len(nonce), len(ct))
	}
	if got, err := KmsDecrypt(&key, nonce, ct, nil); err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("round trip = %q %v", got, err)
	}
	if _, err := KmsDecrypt(&other, nonce, ct, nil); err == nil {
		t.Error("wrong key decrypted")
	}
	ct2, nonce2, _ := KmsEncrypt(&key, plaintext, nil)
	if bytes.Equal(nonce, nonce2) || bytes.Equal(ct, ct2) {
		t.Error("two encryptions share a nonce or ciphertext")
	}
	_, err = KmsDecrypt(&key, make([]byte, 11), nil, nil)
	if err == nil || err.Error() != "decryption failed: invalid nonce length: expected 12 bytes, got 11" {
		t.Errorf("invalid nonce error = %v", err)
	}
	ct, nonce, _ = KmsEncrypt(&key, []byte("bound to a path"), []byte("machines/bmc/a/root"))
	if got, err := KmsDecrypt(&key, nonce, ct, []byte("machines/bmc/a/root")); err != nil || string(got) != "bound to a path" {
		t.Fatalf("same aad = %q %v", got, err)
	}
	_, err = KmsDecrypt(&key, nonce, ct, []byte("machines/bmc/b/root"))
	if err == nil || err.Error() != "decryption failed: AES-256-GCM decryption failed" {
		t.Errorf("aad mismatch error = %v", err)
	}
}

// AES-256-GCM known answer: NIST GCM test case 16 (the McGrew-Viega
// specification, 256-bit key with associated data). KmsDecrypt must accept
// ciphertext||tag exactly as the Rust aes-gcm crate produces and consumes
// it.
func TestKmsDecryptKnownAnswer(t *testing.T) {
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var key [32]byte
	copy(key[:], unhex("feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308"))
	nonce := unhex("cafebabefacedbaddecaf888")
	aad := unhex("feedfacedeadbeeffeedfacedeadbeefabaddad2")
	plaintext := unhex("d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a721c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b39")
	ciphertext := unhex("522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662")
	tag := unhex("76fc6ece0f4e1768cddf8853bb2d551b")
	got, err := KmsDecrypt(&key, nonce, append(append([]byte{}, ciphertext...), tag...), aad)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("known answer decrypt = %x %v", got, err)
	}
}

// The Rust tests of crates/kms-provider/src/providers/integrated.rs and
// multi.rs.
func TestIntegratedAndMultiKmsProviders(t *testing.T) {
	ctx := context.Background()
	provider := NewIntegratedKmsProvider(map[string][32]byte{"my-key": makeTestKey(1)})
	dek := makeTestKey(42)
	wrapped, err := provider.EncryptDek(ctx, "my-key", &dek)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := provider.DecryptDek(ctx, "my-key", wrapped); err != nil || got != dek {
		t.Fatalf("unwrap = %v %v", got, err)
	}
	_, err = provider.DecryptDek(ctx, "nonexistent", wrapped)
	if err == nil || err.Error() != "key not found: nonexistent" {
		t.Errorf("wrong kek error = %v", err)
	}
	if !provider.CanDecryptKek("my-key") || provider.CanDecryptKek("unknown") {
		t.Error("CanDecryptKek is wrong")
	}
	generated, wrapped, err := provider.GenerateAndWrapDek(ctx, "my-key")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := provider.DecryptDek(ctx, "my-key", wrapped); err != nil || got != generated {
		t.Fatalf("generated unwrap = %v %v", got, err)
	}

	t.Run("from config", func(t *testing.T) {
		encode := func(k [32]byte) string { return base64.StdEncoding.EncodeToString(k[:]) }
		file := filepath.Join(t.TempDir(), "test-key")
		if err := os.WriteFile(file, []byte(encode(makeTestKey(2))+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("NICO_GO_TEST_KMS_KEY_1", encode(makeTestKey(1)))
		envName, value := "NICO_GO_TEST_KMS_KEY_1", encode(makeTestKey(3))
		p, err := NewIntegratedKmsProviderFromConfig(map[string]KeySource{
			"env-key":   {Env: &envName},
			"file-key":  {File: &file},
			"value-key": {Value: &value},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"env-key", "file-key", "value-key"} {
			if !p.CanDecryptKek(id) {
				t.Errorf("%s not loaded", id)
			}
		}
		// The key loaded from the file is the key that was written there.
		direct := NewIntegratedKmsProvider(map[string][32]byte{"file-key": makeTestKey(2)})
		wrapped, _ := direct.EncryptDek(ctx, "file-key", &dek)
		if got, err := p.DecryptDek(ctx, "file-key", wrapped); err != nil || got != dek {
			t.Errorf("file key mismatch: %v", err)
		}
		bad, short := "not-valid-base64!!!", base64.StdEncoding.EncodeToString(make([]byte, 16))
		missing := "NICO_GO_TEST_KMS_KEY_UNSET"
		for name, src := range map[string]KeySource{"bad base64": {Value: &bad}, "16 bytes": {Value: &short}, "unset env": {Env: &missing}} {
			if _, err := NewIntegratedKmsProviderFromConfig(map[string]KeySource{"key": src}); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
		if _, err := NewIntegratedKmsProviderFromConfig(nil); err == nil || err.Error() != "no KMS keys configured" {
			t.Errorf("empty config error = %v", err)
		}
	})

	t.Run("multi", func(t *testing.T) {
		a := NewIntegratedKmsProvider(map[string][32]byte{"key-a": makeTestKey(1)})
		b := NewIntegratedKmsProvider(map[string][32]byte{"key-b": makeTestKey(2)})
		multi := NewMultiKmsProvider(a, []KmsBackend{a, b})
		wrapped, err := multi.EncryptDek(ctx, "key-a", &dek)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := multi.DecryptDek(ctx, "key-a", wrapped); err != nil || got != dek {
			t.Fatalf("active unwrap: %v", err)
		}
		// A DEK wrapped by the non-active provider routes to it by kek_id.
		wrappedB, _ := b.EncryptDek(ctx, "key-b", &dek)
		if got, err := multi.DecryptDek(ctx, "key-b", wrappedB); err != nil || got != dek {
			t.Fatalf("routed unwrap: %v", err)
		}
		if !multi.CanDecryptKek("key-a") || !multi.CanDecryptKek("key-b") || multi.CanDecryptKek("unknown") {
			t.Error("CanDecryptKek is wrong")
		}
		_, err = multi.DecryptDek(ctx, "unknown-key", wrapped)
		if err == nil || err.Error() != `key not found: no KMS provider found for kek_id "unknown-key"` {
			t.Errorf("unknown kek error = %v", err)
		}
		// New writes only go through the active provider.
		if _, err := multi.EncryptDek(ctx, "key-b", &dek); err == nil {
			t.Error("write with a non-active provider's key succeeded")
		}
		generated, w, err := multi.GenerateAndWrapDek(ctx, "key-a")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := multi.DecryptDek(ctx, "key-a", w); err != nil || got != generated {
			t.Fatalf("generate and wrap: %v", err)
		}
		if ids := multi.KekIDs(); len(ids) != 2 || ids[0] != "key-a" || ids[1] != "key-b" {
			t.Errorf("KekIDs = %v", ids)
		}
	})
}

// The Rust tests of crates/api-core/src/secrets/routing.rs.
func TestSecretRouting(t *testing.T) {
	kek := func(r *SecretRouting, path string) string {
		t.Helper()
		id, err := r.ActiveKekForPath(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return id
	}
	r := NewSecretRouting([][2]string{{"/", "default-key"}, {"machines/bmc", "bmc-key"}, {"a", "a-key"}})
	for path, want := range map[string]string{
		"machines/bmc/aa:bb/root":         "bmc-key",
		"ufm/fabric/auth":                 "default-key",
		"machines/bmc-archive/aa:bb/root": "default-key",
		"a/bc":                            "a-key",
		"xyz":                             "default-key",
		"/_vault_import":                  "default-key",
	} {
		if got := kek(r, path); got != want {
			t.Errorf("%s -> %s, want %s", path, got, want)
		}
	}
	partial := NewSecretRouting([][2]string{{"machines/bmc", "bmc-key"}})
	_, err := partial.ActiveKekForPath("ufm/x/auth")
	if err == nil || err.Error() != `routing configuration error: no routing prefix matches path "ufm/x/auth"` {
		t.Errorf("unrouted error = %v", err)
	}

	for name, cfg := range map[string]map[string]string{
		"no catch-all":         {"machines/bmc": "bmc-key"},
		"empty kek_id":         {"/": ""},
		"colliding prefixes":   {"/": "key1", "machines/bmc": "key2", "machines/bmc/": "key3"},
		"empty prefix":         {"/": "key1", "": "key2"},
		"leading slash prefix": {"/": "key1", "/machines/bmc": "key2"},
	} {
		if _, err := SecretRoutingFromConfig(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	valid, err := SecretRoutingFromConfig(map[string]string{"/": "key1", "machines/bmc": "key2"})
	if err != nil {
		t.Fatal(err)
	}
	if kek(valid, "machines/bmc/x") != "key2" || kek(valid, "other") != "key1" {
		t.Error("from_config routing is wrong")
	}
	routes := valid.Routes()
	if len(routes) != 2 || routes[0] != [2]string{"machines/bmc/", "key2"} || routes[1] != [2]string{"", "key1"} {
		t.Errorf("Routes = %v", routes)
	}
}

// The Rust tests of crates/secrets/src/key_encryption.rs.
func TestKeyEncryption(t *testing.T) {
	var key Aes256Key
	encrypted, err := EncryptWithKey([]byte("secret data"), &key, "kv1")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecryptWithKey(encrypted, &key); err != nil || string(got) != "secret data" {
		t.Fatalf("round trip = %q %v", got, err)
	}
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil || len(raw) == 0 || raw[0] != '{' {
		t.Fatalf("envelope is not base64 JSON: %v", err)
	}
	if !bytes.HasPrefix(raw, []byte(`{"scheme_version":1,"key_id":"kv1","nonce":[`)) || !bytes.Contains(raw, []byte(`],"ciphertext":[`)) {
		t.Errorf("envelope layout = %s", raw)
	}

	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := Aes256KeyFromStoredSecret(short); err == nil || !strings.Contains(err.Error(), "32") {
		t.Errorf("short key error = %v", err)
	}
	good := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if k, err := Aes256KeyFromStoredSecret("  " + good + "\n"); err != nil || k != key {
		t.Errorf("stored secret = %v %v", k, err)
	}

	jsonText := `{"client_id":"c","client_secret":"s"}`
	enc, _ := EncryptWithKey([]byte(jsonText), &key, "kv1")
	if plain, err := DecryptWithKey(enc, &key); err != nil || string(plain) != jsonText {
		t.Errorf("json round trip = %q %v", plain, err)
	}
	if _, err := DecryptWithKey(jsonText, &key); err == nil {
		t.Error("plaintext JSON decrypted")
	}
	enc2, _ := EncryptWithKey([]byte("secret"), &key, "kv2")
	if id, err := EnvelopeKeyID(enc2); err != nil || id != "kv2" {
		t.Errorf("EnvelopeKeyID = %q %v", id, err)
	}
	other := makeTestKey(9)
	if _, err := DecryptWithKey(enc2, &other); err == nil {
		t.Error("wrong key decrypted")
	}
	if _, err := EncryptWithKey([]byte("x"), &key, ""); err == nil {
		t.Error("empty key id accepted")
	}

	// An envelope written in the documented format with fixed values: the
	// zero key, a zero nonce, and the AES-256-GCM encryption of an empty
	// plaintext (which is just the tag, 530f8afbc74536b9a963b4f1c4cb738b).
	tag, _ := hex.DecodeString("530f8afbc74536b9a963b4f1c4cb738b")
	var doc bytes.Buffer
	doc.WriteString(`{"scheme_version":1,"key_id":"kv1","nonce":[0,0,0,0,0,0,0,0,0,0,0,0],"ciphertext":`)
	appendByteArray(&doc, tag)
	doc.WriteString(`}`)
	fixed := base64.StdEncoding.EncodeToString(doc.Bytes())
	if plain, err := DecryptWithKey(fixed, &key); err != nil || len(plain) != 0 {
		t.Errorf("fixed envelope = %x %v", plain, err)
	}
	for name, bad := range map[string]string{
		"unknown field":  `{"scheme_version":1,"key_id":"kv1","nonce":[0,0,0,0,0,0,0,0,0,0,0,0],"ciphertext":[],"extra":1}`,
		"wrong version":  `{"scheme_version":2,"key_id":"kv1","nonce":[0,0,0,0,0,0,0,0,0,0,0,0],"ciphertext":[]}`,
		"short nonce":    `{"scheme_version":1,"key_id":"kv1","nonce":[0,0,0],"ciphertext":[]}`,
		"missing key id": `{"scheme_version":1,"nonce":[0,0,0,0,0,0,0,0,0,0,0,0],"ciphertext":[]}`,
		"byte overflow":  `{"scheme_version":1,"key_id":"kv1","nonce":[0,0,0,0,0,0,0,0,0,0,0,0],"ciphertext":[256]}`,
	} {
		if _, err := EnvelopeKeyID(base64.StdEncoding.EncodeToString([]byte(bad))); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	priv, pub, err := GenerateES256KeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(priv, []byte("-----BEGIN PRIVATE KEY-----\n")) || !strings.HasPrefix(pub, "-----BEGIN PUBLIC KEY-----\n") {
		t.Errorf("PEM headers: %q %q", priv[:30], pub[:30])
	}
}
