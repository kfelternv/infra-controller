package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"net/url"
	"strings"
	"time"
)

// Certificate is carbide_secrets::certificates::Certificate. As in Core's
// Vault provider, PublicKey holds the issued certificate (PEM), PrivateKey
// its key (PEM) and IssuingCA the CA certificate (PEM).
type Certificate struct {
	IssuingCA  []byte
	PrivateKey []byte
	PublicKey  []byte
}

// CertificateProvider is carbide_secrets::certificates::CertificateProvider:
// `get_certificate(unique_identifier, alt_names: Option<String>, ttl:
// Option<String>)`.
type CertificateProvider interface {
	GetCertificate(ctx context.Context, uniqueIdentifier string, altNames, ttl *string) (Certificate, error)
}

// SetCertificateProvider sets Core's `certificate_provider`. Call it before
// serving.
func (s *Server) SetCertificateProvider(provider CertificateProvider) { s.certificates = provider }

func (s *Server) getCertificate(ctx context.Context, uniqueIdentifier string, altNames, ttl *string) (Certificate, error) {
	if s.certificates == nil {
		return Certificate{}, errors.New("no certificate provider is configured")
	}
	return s.certificates.GetCertificate(ctx, uniqueIdentifier, altNames, ttl)
}

// X509CertificateProvider issues machine client certificates from a CA key
// pair held in memory, with crypto/x509.
//
// It stands in for Core's Vault PKI provider (ForgeVaultClient,
// crates/secrets/src/forge_vault.rs:1150): Core asks Vault's PKI role to
// generate the key and certificate; nothing here talks to Vault. What it
// keeps from Core's request: the URI SAN
// `spiffe://{trust domain}/{machine base path}/{unique identifier}`, the
// alt names, the TTL (the caller's, or a random whole number of hours in
// [432, 720)), and the three PEM outputs. What the Vault role decides in
// Core and is fixed here: an EC P-256 key, client and server auth usage, an
// empty subject, a 30 second not-before backdate.
type X509CertificateProvider struct {
	caCert    *x509.Certificate
	caCertPEM []byte
	caKey     any

	// SpiffeTrustDomain and SpiffeMachineBasePath are the Vault client
	// config's `spiffe_trust_domain` and `spiffe_machine_base_path`.
	SpiffeTrustDomain     string
	SpiffeMachineBasePath string
}

// Core's defaults for the SPIFFE settings.
const (
	DefaultSpiffeTrustDomain     = "nico.local"
	DefaultSpiffeMachineBasePath = "/forge-system/machine/"
)

// NewX509CertificateProvider builds the provider from a PEM CA certificate
// and its PEM private key.
func NewX509CertificateProvider(caCertPEM, caKeyPEM []byte) (*X509CertificateProvider, error) {
	pair, err := tls.X509KeyPair(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("certificate authority key pair: %w", err)
	}
	caCert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("certificate authority certificate: %w", err)
	}
	if !caCert.IsCA {
		return nil, errors.New("certificate authority certificate is not a CA")
	}
	return &X509CertificateProvider{
		caCert:                caCert,
		caCertPEM:             pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw}),
		caKey:                 pair.PrivateKey,
		SpiffeTrustDomain:     DefaultSpiffeTrustDomain,
		SpiffeMachineBasePath: DefaultSpiffeMachineBasePath,
	}, nil
}

// GetCertificate is GetCertificateHelper::execute.
func (p *X509CertificateProvider) GetCertificate(_ context.Context, uniqueIdentifier string, altNames, ttl *string) (Certificate, error) {
	// machine_spiffe_uri (crates/secrets/src/certificates.rs:23)
	base := strings.Trim(strings.TrimSpace(p.SpiffeMachineBasePath), "/")
	uri := fmt.Sprintf("spiffe://%s/%s/%s", p.SpiffeTrustDomain, base, uniqueIdentifier)
	if base == "" {
		uri = fmt.Sprintf("spiffe://%s/%s", p.SpiffeTrustDomain, uniqueIdentifier)
	}
	spiffeID, err := url.Parse(uri)
	if err != nil {
		return Certificate{}, fmt.Errorf("spiffe id: %w", err)
	}

	var lifetime time.Duration
	if ttl != nil {
		// Vault duration format; Go's parser covers the s/m/h forms.
		if lifetime, err = time.ParseDuration(*ttl); err != nil {
			return Certificate{}, fmt.Errorf("ttl %q: %w", *ttl, err)
		}
	} else {
		lifetime = time.Duration(432+mathrand.IntN(720-432)) * time.Hour
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 159))
	if err != nil {
		return Certificate{}, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{},
		NotBefore:    now.Add(-30 * time.Second),
		NotAfter:     now.Add(lifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyAgreement,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		URIs:         []*url.URL{spiffeID},
	}
	if altNames != nil {
		for _, name := range strings.Split(*altNames, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if ip := net.ParseIP(name); ip != nil {
				template.IPAddresses = append(template.IPAddresses, ip)
			} else {
				template.DNSNames = append(template.DNSNames, name)
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.caCert, &key.PublicKey, p.caKey)
	if err != nil {
		return Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return Certificate{}, err
	}
	return Certificate{
		IssuingCA:  p.caCertPEM,
		PublicKey:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		PrivateKey: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}, nil
}
