package secrets

import "context"

// Port of crates/secrets/src/chained_reader.rs.

// UfmLocalCredentialRemediation is the operator action when a local UFM
// credential is active or required.
const UfmLocalCredentialRemediation = "when environment credentials supply the UFM fabric, update them and restart NICo; otherwise " +
	"update the watched credential file (environment credentials take precedence over the file)"

// UfmBackendSourceRemediation is the operator action for switching the whole
// site back to backend-managed UFM credentials.
const UfmBackendSourceRemediation = "to restore persistent backend ownership for all UFM fabrics, set " +
	"credentials.ufm_source = \"backend\" and restart NICo"

// BmcSiteWideRootV0LocalCredentialRemediation is the operator action when
// local sources own version 0 of the site-wide BMC root.
const BmcSiteWideRootV0LocalCredentialRemediation = "before any managed device uses version 0, add or correct bmc_site_wide_root in the " +
	"configured environment or watched credential file (environment changes require a NICo " +
	"restart); after ingestion, keep version 0 unchanged; coordinated BMC credential rotation is " +
	"not safe while DPF manages DPUs with one shared BMC Secret; see " +
	"https://github.com/NVIDIA/infra-controller/issues/6147"

// BmcSiteWideRootV0BackendSourceRemediation is the operator action for
// returning version 0 of the site-wide BMC root to the persistent backend.
const BmcSiteWideRootV0BackendSourceRemediation = "to restore persistent backend ownership for version 0, set " +
	"credentials.bmc_site_wide_root_source = \"backend\" and restart NICo"

// ChainedCredentialReader asks each reader in order and returns the first
// credential found. A reader error stops the chain.
type ChainedCredentialReader struct {
	readers []CredentialReader
}

// NewChainedCredentialReader mirrors `ChainedCredentialReader::from`.
func NewChainedCredentialReader(readers []CredentialReader) *ChainedCredentialReader {
	return &ChainedCredentialReader{readers: readers}
}

func (c *ChainedCredentialReader) GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error) {
	for _, reader := range c.readers {
		credentials, err := reader.GetCredentials(ctx, key)
		if err != nil {
			return nil, err
		}
		if credentials != nil {
			return credentials, nil
		}
	}
	return nil, nil
}

// UfmBackendCredentialBlocker stops UFM credential lookup before the
// persistent backend portion of a reader chain when local sources own UFM
// credentials. Place it after the local environment and file readers.
type UfmBackendCredentialBlocker struct{}

func (UfmBackendCredentialBlocker) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	k, ok := key.(UfmAuth)
	if !ok {
		return nil, nil
	}
	return nil, &Error{Kind: UfmCredentialReadBlocked, Fabric: k.Fabric}
}

// BmcSiteWideRootV0BackendCredentialBlocker stops version 0 site-wide BMC
// root lookup before the persistent backend when local sources own it.
// Versioned roots and all other BMC credentials continue through the chain.
type BmcSiteWideRootV0BackendCredentialBlocker struct{}

func (BmcSiteWideRootV0BackendCredentialBlocker) GetCredentials(_ context.Context, key CredentialKey) (*Credentials, error) {
	if !isBmcSiteWideRootV0(key) {
		return nil, nil
	}
	return nil, &Error{Kind: BmcSiteWideRootV0CredentialReadBlocked}
}

// NonUfmCredentialReader delegates every non-UFM lookup while making local
// UFM entries invisible.
type NonUfmCredentialReader struct {
	reader CredentialReader
}

// NewNonUfmCredentialReader wraps reader and suppresses its UfmAuth lookups.
func NewNonUfmCredentialReader(reader CredentialReader) *NonUfmCredentialReader {
	return &NonUfmCredentialReader{reader: reader}
}

func (r *NonUfmCredentialReader) GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error) {
	if _, ok := key.(UfmAuth); ok {
		return nil, nil
	}
	return r.reader.GetCredentials(ctx, key)
}

// NonBmcSiteWideRootV0CredentialReader delegates every lookup except the
// version 0 site-wide BMC root.
type NonBmcSiteWideRootV0CredentialReader struct {
	reader CredentialReader
}

// NewNonBmcSiteWideRootV0CredentialReader wraps reader and suppresses only
// the unversioned site-wide BMC root.
func NewNonBmcSiteWideRootV0CredentialReader(reader CredentialReader) *NonBmcSiteWideRootV0CredentialReader {
	return &NonBmcSiteWideRootV0CredentialReader{reader: reader}
}

func (r *NonBmcSiteWideRootV0CredentialReader) GetCredentials(ctx context.Context, key CredentialKey) (*Credentials, error) {
	if isBmcSiteWideRootV0(key) {
		return nil, nil
	}
	return r.reader.GetCredentials(ctx, key)
}
