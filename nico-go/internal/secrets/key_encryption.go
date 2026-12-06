package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strconv"
	"strings"
)

// Port of crates/secrets/src/key_encryption.rs.
//
// Envelope format (scheme version 1): standard base64 of the UTF-8 JSON
// document {"scheme_version":1,"key_id":"…","nonce":[…],"ciphertext":[…]},
// where nonce (12 bytes) and ciphertext are JSON arrays of byte values.

// SchemeVersionV1 is AES-256-GCM with a 32-byte key.
const SchemeVersionV1 = 1

// Aes256Key is 32-byte AES-256 key material.
type Aes256Key = [32]byte

// KeyEncryptionErrorKind mirrors the variants of `KeyEncryptionError`.
type KeyEncryptionErrorKind int

const (
	KeyEncryptionKeyGen KeyEncryptionErrorKind = iota
	KeyEncryptionEncrypt
	KeyEncryptionDecrypt
)

// KeyEncryptionError mirrors Rust's `KeyEncryptionError`.
type KeyEncryptionError struct {
	Kind KeyEncryptionErrorKind
	Msg  string
}

func (e *KeyEncryptionError) Error() string {
	switch e.Kind {
	case KeyEncryptionKeyGen:
		return "key generation failed: " + e.Msg
	case KeyEncryptionEncrypt:
		return "encryption failed: " + e.Msg
	}
	return "decryption failed: " + e.Msg
}

// strictStdBase64Decode decodes padded standard base64 the way Rust's
// `base64::engine::general_purpose::STANDARD` does: no embedded newlines and
// no non-canonical trailing bits (Go's default decoder accepts both).
func strictStdBase64Decode(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("Invalid symbol %d, offset %d.", s[strings.IndexAny(s, "\r\n")], strings.IndexAny(s, "\r\n"))
	}
	return base64.StdEncoding.Strict().DecodeString(s)
}

// Aes256KeyFromStoredSecret decodes machine-identity encryption key material
// from its stored form: standard base64 of exactly 32 bytes.
func Aes256KeyFromStoredSecret(stored string) (Aes256Key, error) {
	var key Aes256Key
	raw, err := strictStdBase64Decode(strings.TrimSpace(stored))
	if err != nil {
		return key, &KeyEncryptionError{Kind: KeyEncryptionEncrypt, Msg: fmt.Sprintf("encryption secret is not valid base64: %v", err)}
	}
	if len(raw) != 32 {
		return key, &KeyEncryptionError{Kind: KeyEncryptionEncrypt, Msg: fmt.Sprintf(
			"encryption secret must decode to exactly 32 bytes for AES-256 (got %d bytes); use e.g. `openssl rand -base64 32`", len(raw))}
	}
	copy(key[:], raw)
	return key, nil
}

func appendByteArray(b *bytes.Buffer, data []byte) {
	b.WriteByte('[')
	for i, v := range data {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(int(v)))
	}
	b.WriteByte(']')
}

func envelopeJSONBytes(keyID string, nonce [12]byte, ciphertext []byte) ([]byte, error) {
	if len(keyID) == 0 || len(keyID) > 255 {
		return nil, &KeyEncryptionError{Kind: KeyEncryptionEncrypt, Msg: "encryption_key_id (envelope) must be 1..=255 UTF-8 bytes"}
	}
	var b bytes.Buffer
	b.WriteString(`{"scheme_version":1,"key_id":`)
	appendSerdeString(&b, keyID)
	b.WriteString(`,"nonce":`)
	appendByteArray(&b, nonce[:])
	b.WriteString(`,"ciphertext":`)
	appendByteArray(&b, ciphertext)
	b.WriteByte('}')
	return b.Bytes(), nil
}

type parsedEnvelopeV1 struct {
	keyID      string
	nonce      [12]byte
	ciphertext []byte
}

func intsToBytes(field string, values []int) ([]byte, error) {
	out := make([]byte, len(values))
	for i, v := range values {
		if v < 0 || v > 255 {
			return nil, fmt.Errorf("invalid value: integer `%d`, expected u8 in %s", v, field)
		}
		out[i] = byte(v)
	}
	return out, nil
}

func parseEnvelope(data []byte) (parsedEnvelopeV1, error) {
	var parsed parsedEnvelopeV1
	decryptErr := func(msg string) error {
		return &KeyEncryptionError{Kind: KeyEncryptionDecrypt, Msg: msg}
	}
	var env struct {
		SchemeVersion *int    `json:"scheme_version"`
		KeyID         *string `json:"key_id"`
		Nonce         *[]int  `json:"nonce"`
		Ciphertext    *[]int  `json:"ciphertext"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return parsed, decryptErr(err.Error())
	}
	if dec.More() {
		return parsed, decryptErr("trailing characters")
	}
	switch {
	case env.SchemeVersion == nil:
		return parsed, decryptErr("missing field `scheme_version`")
	case env.KeyID == nil:
		return parsed, decryptErr("missing field `key_id`")
	case env.Nonce == nil:
		return parsed, decryptErr("missing field `nonce`")
	case env.Ciphertext == nil:
		return parsed, decryptErr("missing field `ciphertext`")
	}
	if *env.SchemeVersion < 0 || *env.SchemeVersion > 255 {
		return parsed, decryptErr(fmt.Sprintf("invalid value: integer `%d`, expected u8", *env.SchemeVersion))
	}
	if len(*env.Nonce) != 12 {
		return parsed, decryptErr(fmt.Sprintf("invalid length %d, expected an array of length 12", len(*env.Nonce)))
	}
	nonce, err := intsToBytes("nonce", *env.Nonce)
	if err != nil {
		return parsed, decryptErr(err.Error())
	}
	ciphertext, err := intsToBytes("ciphertext", *env.Ciphertext)
	if err != nil {
		return parsed, decryptErr(err.Error())
	}
	if *env.SchemeVersion != SchemeVersionV1 {
		return parsed, decryptErr("unsupported scheme_version")
	}
	if len(*env.KeyID) == 0 || len(*env.KeyID) > 255 {
		return parsed, decryptErr("envelope key_id must be 1..=255 UTF-8 bytes")
	}
	parsed.keyID = *env.KeyID
	copy(parsed.nonce[:], nonce)
	parsed.ciphertext = ciphertext
	return parsed, nil
}

func parseEnvelopeFromBase64(encryptedBase64 string) (parsedEnvelopeV1, error) {
	combined, err := strictStdBase64Decode(strings.TrimSpace(encryptedBase64))
	if err != nil {
		return parsedEnvelopeV1{}, &KeyEncryptionError{Kind: KeyEncryptionDecrypt, Msg: err.Error()}
	}
	return parseEnvelope(combined)
}

// EnvelopeKeyID returns the key_id embedded in a stored envelope.
func EnvelopeKeyID(encryptedBase64 string) (string, error) {
	env, err := parseEnvelopeFromBase64(encryptedBase64)
	if err != nil {
		return "", err
	}
	return env.keyID, nil
}

func newAes256Gcm(key *[32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptWithKey encrypts plaintext with AES-256-GCM using envelope v1 and
// returns standard base64 of the JSON envelope (Rust: key_encryption::encrypt).
func EncryptWithKey(plaintext []byte, encryptionSecret *Aes256Key, encryptionKeyID string) (string, error) {
	aead, err := newAes256Gcm(encryptionSecret)
	if err != nil {
		return "", &KeyEncryptionError{Kind: KeyEncryptionEncrypt, Msg: err.Error()}
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", &KeyEncryptionError{Kind: KeyEncryptionEncrypt, Msg: fmt.Sprintf("OS RNG failed while generating AES-GCM nonce: %v", err)}
	}
	ciphertext := aead.Seal(nil, nonce[:], plaintext, nil)
	envelope, err := envelopeJSONBytes(encryptionKeyID, nonce, ciphertext)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(envelope), nil
}

// DecryptWithKey decrypts a value produced by EncryptWithKey
// (Rust: key_encryption::decrypt).
func DecryptWithKey(encryptedBase64 string, encryptionSecret *Aes256Key) ([]byte, error) {
	envelope, err := parseEnvelopeFromBase64(encryptedBase64)
	if err != nil {
		return nil, err
	}
	aead, err := newAes256Gcm(encryptionSecret)
	if err != nil {
		return nil, &KeyEncryptionError{Kind: KeyEncryptionDecrypt, Msg: err.Error()}
	}
	plaintext, err := aead.Open(nil, envelope.nonce[:], envelope.ciphertext, nil)
	if err != nil {
		return nil, &KeyEncryptionError{Kind: KeyEncryptionDecrypt, Msg: "aead::Error"}
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}

// GenerateES256KeyPair generates an ECDSA P-256 signing key pair and returns
// the PKCS#8 private key PEM bytes and the SPKI public key PEM.
func GenerateES256KeyPair() ([]byte, string, error) {
	keyGenErr := func(err error) error {
		return &KeyEncryptionError{Kind: KeyEncryptionKeyGen, Msg: err.Error()}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", &KeyEncryptionError{Kind: KeyEncryptionKeyGen, Msg: fmt.Sprintf("Could not generate SecretKey from system RNG: %v", err)}
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, "", keyGenErr(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, "", keyGenErr(err)
	}
	privatePEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	return privatePEM, string(publicPEM), nil
}
