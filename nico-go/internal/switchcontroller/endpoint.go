package switchcontroller

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/NVIDIA/infra-controller/nico-go/internal/componentmanager"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
)

// fetchSwitchNvosCredentials is endpoint.rs::fetch_switch_nvos_credentials.
func fetchSwitchNvosCredentials(ctx context.Context, credentials secrets.CredentialReader, bmcMac nettype.MAC) (secrets.Credentials, error) {
	creds, err := credentials.GetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: bmcMac})
	if err != nil {
		return secrets.Credentials{}, generic("failed to read NVOS admin credentials for BMC MAC %s: %s", bmcMac, err)
	}
	if creds == nil {
		return secrets.Credentials{}, generic("no NVOS admin credentials configured for BMC MAC %s", bmcMac)
	}
	return *creds, nil
}

// switchEndpointFromRow is endpoint.rs::switch_endpoint_from_row.
func switchEndpointFromRow(row componentmanager.SwitchEndpointRow, nvosCredentials secrets.Credentials) (componentmanager.SwitchEndpoint, error) {
	if row.NvosMac == nil || row.NvosIP == nil {
		// Core prints the id with `{:?}`.
		return componentmanager.SwitchEndpoint{}, generic(
			"switch %s: missing NVOS MAC or IP required for component manager operations", row.SwitchID)
	}
	return componentmanager.SwitchEndpoint{
		BmcIP:           row.BmcIP,
		BmcMac:          row.BmcMac,
		NvosIP:          *row.NvosIP,
		NvosMac:         *row.NvosMac,
		BmcCredentials:  nvosCredentials,
		NvosCredentials: nvosCredentials,
		NvosHostName:    componentmanager.NoneIfEmpty(row.NvosHostname),
	}, nil
}

// resolveSwitchEndpoint is endpoint.rs::resolve_switch_endpoint.
func resolveSwitchEndpoint(ctx context.Context, id ID, db *sql.DB, credentials secrets.CredentialReader) (componentmanager.SwitchEndpoint, error) {
	rows, err := componentmanager.FindSwitchEndpointsByIDs(ctx, db, []string{id.String()})
	if err != nil {
		return componentmanager.SwitchEndpoint{}, dbErr(err)
	}
	if len(rows) == 0 {
		return componentmanager.SwitchEndpoint{}, generic("switch %s: no endpoint row found in database", id)
	}
	nvosCredentials, err := fetchSwitchNvosCredentials(ctx, credentials, rows[0].BmcMac)
	if err != nil {
		return componentmanager.SwitchEndpoint{}, err
	}
	return switchEndpointFromRow(rows[0], nvosCredentials)
}

// errText is the Display of an error returned by the helpers above, as Core
// embeds it in a cause (`{error}` of a StateHandlerError).
func errText(err error) string { return fmt.Sprint(err) }
