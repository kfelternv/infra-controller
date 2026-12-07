package componentmanager

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// RackComponent is component_common::RackComponent. Only the two switch
// components are ported.
type RackComponent int

const (
	// RackComponentSwitchBmc is RackComponent::SwitchBmc.
	RackComponentSwitchBmc RackComponent = iota
	// RackComponentSwitchNvos is RackComponent::SwitchNvos.
	RackComponentSwitchNvos
)

// String is the variant's Debug name.
func (c RackComponent) String() string {
	if c == RackComponentSwitchNvos {
		return "SwitchNvos"
	}
	return "SwitchBmc"
}

// expectedCredentialStatementTimeout is
// EXPECTED_CREDENTIAL_STATEMENT_TIMEOUT (credentials.rs).
const expectedCredentialStatementTimeout = 5 * time.Second

// ResolveCredentials is credentials::resolve_credentials without request
// overrides (`overrides = None`, the only form the switch state controller
// and the preingestion manager use): the per-device credential, then the
// expected switch's.
func ResolveCredentials(ctx context.Context, pool *sql.DB, reader secrets.CredentialReader, component RackComponent, bmcMac nettype.MAC) (secrets.Credentials, error) {
	// fetch_credentials
	creds, err := fetchVaultCredentials(ctx, component, reader, bmcMac)
	if err != nil {
		return secrets.Credentials{}, err
	}
	if creds != nil {
		return *creds, nil
	}
	expected, err := fetchExpectedCredentials(ctx, component, pool, bmcMac)
	if err != nil {
		return secrets.Credentials{}, err
	}
	slog.Info("using expected inventory credentials because Vault credentials are absent",
		"rack_component", component.String(), "management_mac_address", bmcMac.String())
	return expected, nil
}

// fetchVaultCredentials is credentials::fetch_vault_credentials.
func fetchVaultCredentials(ctx context.Context, component RackComponent, reader secrets.CredentialReader, bmcMac nettype.MAC) (*secrets.Credentials, error) {
	var key secrets.CredentialKey
	if component == RackComponentSwitchNvos {
		key = secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac}
	} else {
		key = secrets.BmcCredentials{CredentialType: secrets.BmcRoot{BmcMacAddress: bmcMac}}
	}
	creds, err := reader.GetCredentials(ctx, key)
	if err != nil {
		// Core formats the key with `{key:?}`; this port prints its key
		// string instead.
		return nil, NewError(ErrInternal, "failed to fetch credentials for %s: %s", key.ToKeyStr(), err)
	}
	return creds, nil
}

// fetchExpectedCredentials is credentials::fetch_expected_credentials: the
// expected switch's credentials, read in a read-only snapshot with a
// statement timeout (DbSessionGuard::begin_read_only_snapshot).
func fetchExpectedCredentials(ctx context.Context, component RackComponent, pool *sql.DB, bmcMac nettype.MAC) (secrets.Credentials, error) {
	mapError := func(err error) error {
		return NewError(ErrInternal, "failed to fetch expected credentials for %s at %s: %s", component, bmcMac, err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return secrets.Credentials{}, mapError(err)
	}
	defer func() { _ = tx.Rollback() }()
	// db::set_read_only_snapshot (lib.rs:1055)
	const snapshot = "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"
	if _, err := tx.ExecContext(ctx, snapshot); err != nil {
		return secrets.Credentials{}, mapError(&QueryError{Query: snapshot, Err: err})
	}
	// db_session.rs:134
	const timeout = "SELECT set_config('statement_timeout', " +
		"LEAST(NULLIF((EXTRACT(EPOCH FROM pg_catalog.current_setting('statement_timeout')::interval) " +
		"* 1000)::bigint, 0), $1::text::bigint)::text, true)"
	if _, err := tx.ExecContext(ctx, timeout, fmt.Sprint(expectedCredentialStatementTimeout.Milliseconds())); err != nil {
		return secrets.Credentials{}, mapError(&QueryError{Query: "set read session statement timeout", Err: err})
	}
	expected, err := FindExpectedSwitchByBmcMac(ctx, tx, bmcMac)
	if err != nil {
		return secrets.Credentials{}, mapError(err)
	}
	if err := tx.Commit(); err != nil {
		return secrets.Credentials{}, mapError(err)
	}
	var creds *secrets.Credentials
	if expected != nil {
		if component == RackComponentSwitchNvos {
			if expected.NvosUsername != nil && expected.NvosPassword != nil {
				c := secrets.NewCredentials(*expected.NvosUsername, *expected.NvosPassword)
				creds = &c
			}
		} else {
			c := secrets.NewCredentials(expected.BmcUsername, expected.BmcPassword)
			creds = &c
		}
	}
	if creds == nil {
		return secrets.Credentials{}, NewError(ErrNotFound, "no credentials found for %s at %s", component, bmcMac)
	}
	return *creds, nil
}

// SwitchEndpointResult is switch_endpoint::SwitchEndpointResult: Err is set
// when the endpoint could not be resolved.
type SwitchEndpointResult struct {
	BmcMac   nettype.MAC
	Endpoint SwitchEndpoint
	Err      error
}

// ResolvePreIngestionSwitchEndpoints is
// switch_endpoint::resolve_pre_ingestion_switch_endpoints without request
// overrides: one outcome per input MAC, in input order. A failure of the
// shared endpoint query fails the whole call.
func ResolvePreIngestionSwitchEndpoints(ctx context.Context, pool *sql.DB, reader secrets.CredentialReader, bmcMacs []nettype.MAC) ([]SwitchEndpointResult, error) {
	rows, err := FindSwitchEndpointsByBmcMacs(ctx, pool, bmcMacs)
	if err != nil {
		return nil, NewError(ErrInternal, "db error resolving switch endpoints: %s", err)
	}
	byMac := make(map[nettype.MAC]SwitchEndpointRow, len(rows))
	for _, row := range rows {
		byMac[row.BmcMac] = row
	}
	results := make([]SwitchEndpointResult, 0, len(bmcMacs))
	for _, bmcMac := range bmcMacs {
		result := SwitchEndpointResult{BmcMac: bmcMac}
		result.Endpoint, result.Err = func() (SwitchEndpoint, error) {
			row, ok := byMac[bmcMac]
			if !ok {
				return SwitchEndpoint{}, NewError(ErrNotFound, "switch BMC MAC %s not found in expected inventory", bmcMac)
			}
			delete(byMac, bmcMac)
			if row.NvosMac == nil || row.NvosIP == nil {
				return SwitchEndpoint{}, NewError(ErrNotFound, "NVOS MAC or IP not available for BMC %s", bmcMac)
			}
			bmcCredentials, err := ResolveCredentials(ctx, pool, reader, RackComponentSwitchBmc, bmcMac)
			if err != nil {
				return SwitchEndpoint{}, err
			}
			nvosCredentials, err := ResolveCredentials(ctx, pool, reader, RackComponentSwitchNvos, bmcMac)
			if err != nil {
				return SwitchEndpoint{}, err
			}
			return SwitchEndpoint{
				BmcIP:           row.BmcIP,
				BmcMac:          bmcMac,
				NvosIP:          *row.NvosIP,
				NvosMac:         *row.NvosMac,
				BmcCredentials:  bmcCredentials,
				NvosCredentials: nvosCredentials,
				NvosHostName:    NoneIfEmpty(row.NvosHostname),
			}, nil
		}()
		results = append(results, result)
	}
	return results, nil
}

// NoneIfEmpty is `Option<String>::none_if_empty`.
func NoneIfEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}
