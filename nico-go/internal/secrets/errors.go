// Package secrets is the Go port of NICo Core's credential store: the
// credential keys and their storage paths (crates/secrets/src/credentials.rs),
// the in-memory store, the reader chain and its source-policy wrappers, the
// env/file local credential sources, the Postgres `secrets` journal with its
// envelope encryption (crates/api-core/src/secrets, crates/api-db/src/secrets.rs,
// crates/kms-provider), and the backend selection of
// crates/api/src/resources.rs.
//
// Not ported, each returning an error that names the missing path: the Vault
// KV backend, the Transit and KMIP KMS providers, the one-time Vault import,
// YAML credential files, and structured (array/dict) environment values.
package secrets

import (
	"errors"
	"fmt"
	"strconv"
)

// ErrorKind mirrors the variants of Rust's `SecretsError`.
type ErrorKind int

const (
	// GenericError wraps any other failure (Rust: SecretsError::GenericError).
	GenericError ErrorKind = iota
	// UfmCredentialReadBlocked: a local UFM source owns credentials but has
	// no entry for the requested fabric.
	UfmCredentialReadBlocked
	// UfmCredentialMutationBlocked: a persistent UFM credential mutation was
	// attempted while local sources own UFM credentials.
	UfmCredentialMutationBlocked
	// BmcSiteWideRootV0CredentialReadBlocked: a local source owns version 0
	// of the site-wide BMC root but has no entry.
	BmcSiteWideRootV0CredentialReadBlocked
	// BmcSiteWideRootV0CredentialMutationBlocked: a persistent mutation of
	// version 0 of the site-wide BMC root was attempted while local sources
	// own it.
	BmcSiteWideRootV0CredentialMutationBlocked
)

// Error is the Go form of Rust's `SecretsError`.
type Error struct {
	Kind ErrorKind
	// Err is the wrapped report of a GenericError.
	Err error
	// Fabric is set for the two UFM kinds.
	Fabric string
}

// rustDebugString renders s the way Rust's `{:?}` does for the plain ASCII
// strings these messages carry (fabric names, paths, provider names).
func rustDebugString(s string) string { return strconv.Quote(s) }

func (e *Error) Error() string {
	switch e.Kind {
	case GenericError:
		return fmt.Sprintf("Secrets operation failed: %v", e.Err)
	case UfmCredentialReadBlocked:
		return fmt.Sprintf("secrets operation failed: credential for UFM fabric %s is absent from the configured local sources; %s; %s",
			rustDebugString(e.Fabric), UfmLocalCredentialRemediation, UfmBackendSourceRemediation)
	case UfmCredentialMutationBlocked:
		return fmt.Sprintf("persistent backend credential mutation is disabled for UFM fabric %s because local sources own all UFM credentials; %s; %s",
			rustDebugString(e.Fabric), UfmLocalCredentialRemediation, UfmBackendSourceRemediation)
	case BmcSiteWideRootV0CredentialReadBlocked:
		return fmt.Sprintf("secrets operation failed: site-wide BMC root version 0 is absent from the configured local sources; %s; %s",
			BmcSiteWideRootV0LocalCredentialRemediation, BmcSiteWideRootV0BackendSourceRemediation)
	case BmcSiteWideRootV0CredentialMutationBlocked:
		return fmt.Sprintf("persistent backend credential mutation is disabled for site-wide BMC root version 0 because local sources own it; %s; %s",
			BmcSiteWideRootV0LocalCredentialRemediation, BmcSiteWideRootV0BackendSourceRemediation)
	}
	return "secrets: unknown error kind"
}

// Unwrap exposes the report inside a GenericError to errors.Is / errors.As.
func (e *Error) Unwrap() error { return e.Err }

// Is makes two *Error values match when their kind (and fabric) agree, so
// callers can test `errors.Is(err, &secrets.Error{Kind: ...})`.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	if t.Kind != e.Kind {
		return false
	}
	if t.Kind == GenericError {
		return t.Err == nil || t.Err == e.Err
	}
	return t.Fabric == "" || t.Fabric == e.Fabric
}

// KindOf returns the SecretsError kind of err, and false when err does not
// carry a *Error.
func KindOf(err error) (ErrorKind, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

func generic(err error) *Error { return &Error{Kind: GenericError, Err: err} }

func genericf(format string, args ...any) *Error {
	return generic(fmt.Errorf(format, args...))
}

// asSecretsError mirrors `impl From<eyre::Report> for SecretsError`: an error
// that is already a *Error stays as it is, anything else becomes a
// GenericError.
func asSecretsError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*Error); ok {
		return err
	}
	return generic(err)
}

// ErrUnported marks a Core code path this package does not implement. The
// message names the path.
var ErrUnported = errors.New("unported")

func unported(what string) error {
	return fmt.Errorf("%w: %s", ErrUnported, what)
}
