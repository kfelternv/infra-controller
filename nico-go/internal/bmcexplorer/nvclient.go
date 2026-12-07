package bmcexplorer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// This file ports the request behaviour of nv-redfish 0.22.2 (the version
// Core pins) that the crawl depends on: how navigation properties are
// followed, `$expand`, the platform quirks that change which requests are
// made or which members are kept, and Core's NvRedfishClientPool around it.

type nvErrKind int

const (
	// nvNetwork is BmcError::ReqwestError.
	nvNetwork nvErrKind = iota
	// nvInvalidResponse is BmcError::InvalidResponse.
	nvInvalidResponse
	// nvJSON is BmcError::JsonError (a body that does not decode).
	nvJSON
	// nvInvalidRequest is BmcError::InvalidRequest.
	nvInvalidRequest
)

// nvErr is nv_redfish::Error::Bmc(BmcError).
type nvErr struct {
	kind   nvErrKind
	url    string
	status int
	text   string
	err    error
}

// bmcDisplay is BmcError's Display.
func (e *nvErr) bmcDisplay() string {
	switch e.kind {
	case nvNetwork:
		return fmt.Sprintf("HTTP client error: %v", e.err)
	case nvInvalidResponse:
		return fmt.Sprintf("Invalid HTTP response - url: %s status: %s text: %s", e.url, httpStatusDisplay(e.status), e.text)
	case nvJSON:
		return fmt.Sprintf("JSON deserialization error: %v", e.err)
	default:
		return "Invalid request: " + e.text
	}
}

// Error is nv_redfish::Error's Display.
func (e *nvErr) Error() string { return "BMC error: " + e.bmcDisplay() }

type crawlErrKind int

const (
	crawlNvRedfish crawlErrKind = iota
	crawlBmcNotProvided
	crawlInvalidValue
)

// crawlErr is bmc_explorer::Error.
type crawlErr struct {
	kind    crawlErrKind
	context string
	nv      *nvErr
	what    string
}

func (e *crawlErr) Error() string {
	switch e.kind {
	case crawlNvRedfish:
		return fmt.Sprintf("redfish error in %s: %s", e.context, e.nv)
	case crawlBmcNotProvided:
		return "BMC has not provided " + e.what
	default:
		return "Invalid value " + e.what
	}
}

func nvCtx(context string, err *nvErr) *crawlErr {
	return &crawlErr{kind: crawlNvRedfish, context: context, nv: err}
}

func notProvided(what string) *crawlErr { return &crawlErr{kind: crawlBmcNotProvided, what: what} }

func invalidValue(what string) *crawlErr { return &crawlErr{kind: crawlInvalidValue, what: what} }

// errClass is bmc_explorer::ErrorClass via nv_redfish_error_class.
type errClass int

const (
	classNone errClass = iota
	classNotFound
	classInternalServerError
)

func nvErrorClass(err *nvErr) errClass {
	if err == nil || err.kind != nvInvalidResponse {
		return classNone
	}
	switch err.status {
	case http.StatusNotFound:
		return classNotFound
	case http.StatusInternalServerError:
		return classInternalServerError
	}
	return classNone
}

// mapCrawlError is site-explorer's map_nv_redfish_explore_error.
func mapCrawlError(err *crawlErr) *explorermodel.EndpointExplorationError {
	if err.kind != crawlNvRedfish {
		return explorermodel.ErrOther(err.Error())
	}
	nv := err.nv
	switch nv.kind {
	case nvNetwork:
		details := fmt.Sprintf("context: %s; network error: %v; source: %s", err.context, nv.err, errSource(nv.err))
		switch {
		case isConnectErr(nv.err):
			return explorermodel.ErrConnectionRefused(details)
		case isTimeoutErr(nv.err):
			return explorermodel.ErrConnectionTimeout(details, 1)
		}
		return explorermodel.ErrUnreachable(&details)
	case nvInvalidResponse:
		status := httpStatusDisplay(nv.status)
		body, code := ptr(nv.text), ptr(uint16(nv.status))
		switch {
		case nv.status == http.StatusForbidden && strings.Contains(nv.url, "FirmwareInventory") && !notLicensed(nv.status, nv.text):
			return explorermodel.ErrVikingFWInventoryForbidden(
				fmt.Sprintf("HTTP %s at %s - this is a known, intermittent issue for DGX H100 BMCs.", status, nv.url), body, code)
		case (nv.status == http.StatusUnauthorized || nv.status == http.StatusForbidden) && !notLicensed(nv.status, nv.text):
			return explorermodel.ErrUnauthorized(fmt.Sprintf("HTTP %s %d at %s (%s)", status, nv.status, err.context, nv.url), body, code)
		}
		return explorermodel.ErrRedfish(fmt.Sprintf("HTTP %s at %s (%s)", status, err.context, nv.url), body, code)
	case nvJSON:
		return explorermodel.ErrRedfish(fmt.Sprintf("context: %s; json error: %v", err.context, nv.err), nil, nil)
	}
	return explorermodel.ErrRedfish(fmt.Sprintf("context: %s; error: %s", err.context, nv), nil, nil)
}

// nvQuirks are the nv-redfish-quirks platform quirks that change the crawl's
// requests or member selection. The schema "repair" quirks, which only make
// vendor documents acceptable to nv-redfish's strict typed decoding, have no
// counterpart: documents are read leniently here.
type nvQuirks struct {
	missingRootNavProperties bool
	// systemMemberSuffixes / managerMemberSuffixes keep only collection
	// members whose odata id ends with one of them (WrongComputerSystemMembers
	// / WrongManagerMembers).
	systemMemberSuffixes       []string
	managerMemberSuffixes      []string
	expandIsNotWorkingProperly bool
	dpuOemComputerSystem       bool
	nullableMembers            bool
}

// classifyQuirks is BmcQuirks::classify over RootEvidence::from_root.
func classifyQuirks(root jmap) nvQuirks {
	var q nvQuirks
	vendor, hasVendor := jStr(root, "Vendor")
	product, _ := jStr(root, "Product")
	version, _ := jStr(root, "RedfishVersion")
	rtp, _ := jStr(jPath(root, "Oem", "Ami"), "RtpVersion")
	switch {
	case vendor == "AMI" && version == "1.11.0":
		q.missingRootNavProperties = true
		q.systemMemberSuffixes = []string{"/DGX", "/HGX_Baseboard_0"}
		q.managerMemberSuffixes = []string{"/BMC", "/HGX_BMC_0", "/HGX_FabricManager_0"}
		q.expandIsNotWorkingProperly = true
	case vendor == "AMI" && rtp == "13.09.1":
		q.expandIsNotWorkingProperly = true
	case vendor == "NVIDIA" && product == "GB BMC":
		q.expandIsNotWorkingProperly = true
	case vendor == "Nvidia" && (product == "Nvidia-BMCMezz" || product == "BlueField-3 DPU" || product == "BlueField-4"):
		q.dpuOemComputerSystem = true
		q.nullableMembers = true
	case strings.HasPrefix(vendor, "LITE-ON"):
		q.missingRootNavProperties = true
	case !hasVendor && version == "1.9.0":
		q.missingRootNavProperties = true
	}
	return q
}

// nv-redfish client settings in Core's NvRedfishClientPool.
const (
	nvConnectTimeout = 5 * time.Second
	nvTimeout        = 120 * time.Second
)

// nvBmc is one connection to a BMC with nv-redfish semantics.
type nvBmc struct {
	http  *http.Client
	ep    endpoint
	creds *Credentials

	// ProtocolFeaturesSupported.ExpandQuery, after quirks.
	expandAll bool
	noLinks   bool
	quirks    nvQuirks
	// connClose adds `Connection: close` (HPE iLO before 7).
	connClose bool
}

func (b *nvBmc) url(id string) string { return "https://" + b.ep.authority() + id }

// getRaw GETs one odata id and returns the decoded document.
func (b *nvBmc) getRaw(ctx context.Context, id string) (any, *nvErr) {
	url := b.url(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &nvErr{kind: nvInvalidRequest, text: err.Error()}
	}
	if b.ep.forwarded != "" {
		req.Header.Set("Forwarded", b.ep.forwarded)
	}
	if b.connClose {
		req.Close = true
	}
	if b.creds != nil {
		req.SetBasicAuth(b.creds.Username, b.creds.Password)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, &nvErr{kind: nvNetwork, url: url, err: err}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &nvErr{kind: nvInvalidResponse, url: url, status: resp.StatusCode, text: string(text)}
	}
	if err != nil {
		return nil, &nvErr{kind: nvNetwork, url: url, err: err}
	}
	v, jerr := decodeJSON(text)
	if jerr != nil {
		return nil, &nvErr{kind: nvJSON, url: url, err: jerr}
	}
	return v, nil
}

// get GETs one odata id that must be a JSON object.
func (b *nvBmc) get(ctx context.Context, id string) (jmap, *nvErr) {
	v, err := b.getRaw(ctx, id)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, &nvErr{kind: nvJSON, url: b.url(id), err: errors.New("invalid type: expected a map")}
	}
	return m, nil
}

// isReference reports whether a navigation property is only a link: an
// object whose single member is "@odata.id" (nv-redfish-core NavProperty).
func isReference(m jmap) bool {
	if len(m) != 1 {
		return false
	}
	_, ok := m["@odata.id"].(string)
	return ok
}

// withQuery appends a query to an odata id that may already carry one.
func withQuery(id, query string) string {
	if strings.Contains(id, "?") {
		return id + "&" + query
	}
	return id + "?" + query
}

// navGet is NavProperty::get: an expanded property is used as it is, a
// reference is fetched.
func (b *nvBmc) navGet(ctx context.Context, nav jmap) (jmap, *nvErr) {
	if !isReference(nav) {
		return nav, nil
	}
	return b.get(ctx, odataID(nav))
}

// expandProperty is NvBmc::expand_property: fetch a reference, asking the
// BMC to expand one level when it says it can.
func (b *nvBmc) expandProperty(ctx context.Context, nav jmap) (jmap, *nvErr) {
	if !isReference(nav) {
		return nav, nil
	}
	return b.expandID(ctx, odataID(nav))
}

func (b *nvBmc) expandID(ctx context.Context, id string) (jmap, *nvErr) {
	switch {
	case b.noLinks:
		return b.get(ctx, withQuery(id, "$expand=."))
	case b.expandAll:
		return b.get(ctx, withQuery(id, "$expand=*($levels=1)"))
	}
	return b.get(ctx, id)
}

// restrictExpand is NvBmc::restrict_expand.
func (b *nvBmc) restrictExpand() {
	b.expandAll, b.noLinks = false, false
}

// memberNavs returns a collection's member navigation properties. With the
// NullableMembers quirk null members are dropped; keep, when set, filters
// members by their odata id suffix.
func (b *nvBmc) memberNavs(collection jmap, suffixes []string) []jmap {
	arr, _ := jArr(collection, "Members")
	out := make([]jmap, 0, len(arr))
	for _, item := range arr {
		m := asMap(item)
		if m == nil {
			continue
		}
		if len(suffixes) > 0 {
			id := odataID(m)
			keep := false
			for _, s := range suffixes {
				if strings.HasSuffix(id, s) {
					keep = true
					break
				}
			}
			if !keep {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// collectionMembers expands a collection reference and resolves each member.
func (b *nvBmc) collectionMembers(ctx context.Context, nav jmap) ([]jmap, *nvErr) {
	collection, err := b.expandProperty(ctx, nav)
	if err != nil {
		return nil, err
	}
	return b.resolveMembers(ctx, collection, nil)
}

func (b *nvBmc) resolveMembers(ctx context.Context, collection jmap, suffixes []string) ([]jmap, *nvErr) {
	navs := b.memberNavs(collection, suffixes)
	out := make([]jmap, 0, len(navs))
	for _, nav := range navs {
		m, err := b.navGet(ctx, nav)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// nvServiceRoot is nv_redfish::ServiceRoot.
type nvServiceRoot struct {
	bmc  *nvBmc
	root jmap
	// oemKeys keeps the document order of the root's Oem keys.
	oemKeys []string
}

func (r *nvServiceRoot) vendor() (string, bool)  { return jStr(r.root, "Vendor") }
func (r *nvServiceRoot) product() (string, bool) { return jStr(r.root, "Product") }

// rootNav returns the root's navigation property `name`; with the
// MissingRootNavProperties quirk an absent one is synthesized as
// `<root>/<name>`.
func (r *nvServiceRoot) rootNav(name string) jmap {
	if nav := jObj(r.root, name); nav != nil {
		return nav
	}
	if r.bmc.quirks.missingRootNavProperties {
		return jmap{"@odata.id": odataID(r.root) + "/" + name}
	}
	return nil
}

// newServiceRoot is ServiceRoot::new: GET /redfish/v1, classify the platform,
// read the protocol features.
func newServiceRoot(ctx context.Context, bmc *nvBmc) (*nvServiceRoot, *nvErr) {
	url := bmc.url("/redfish/v1")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &nvErr{kind: nvInvalidRequest, text: err.Error()}
	}
	if bmc.ep.forwarded != "" {
		req.Header.Set("Forwarded", bmc.ep.forwarded)
	}
	if bmc.creds != nil {
		req.SetBasicAuth(bmc.creds.Username, bmc.creds.Password)
	}
	resp, err := bmc.http.Do(req)
	if err != nil {
		return nil, &nvErr{kind: nvNetwork, url: url, err: err}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &nvErr{kind: nvInvalidResponse, url: url, status: resp.StatusCode, text: string(text)}
	}
	if err != nil {
		return nil, &nvErr{kind: nvNetwork, url: url, err: err}
	}
	v, jerr := decodeJSON(text)
	root, ok := v.(map[string]any)
	if jerr == nil && !ok {
		jerr = errors.New("invalid type: expected a map")
	}
	if jerr != nil {
		return nil, &nvErr{kind: nvJSON, url: url, err: jerr}
	}
	if _, ok := jStr(root, "@odata.id"); !ok {
		return nil, &nvErr{kind: nvJSON, url: url, err: errors.New("missing field `@odata.id`")}
	}
	bmc.quirks = classifyQuirks(root)
	expand := jPath(root, "ProtocolFeaturesSupported", "ExpandQuery")
	bmc.expandAll, _ = jBool(expand, "ExpandAll")
	bmc.noLinks, _ = jBool(expand, "NoLinks")
	if bmc.quirks.expandIsNotWorkingProperly {
		bmc.restrictExpand()
	}
	return &nvServiceRoot{bmc: bmc, root: root, oemKeys: objectKeysInOrder(text, "Oem")}, nil
}

// nvPool is Core's NvRedfishClientPool for direct (non bmc-proxy) access.
// The one-hour service-root cache and the ETag response cache of the Rust
// pool are not kept: every exploration reads the BMC afresh.
type nvPool struct {
	http  *http.Client
	proxy *HostPortPair
	// dynamic, when set, replaces proxy with the current value of the
	// runtime `bmc_proxy` setting.
	dynamic *ProxySetting
}

// serviceRoot is NvRedfishClientPool::service_root_with_cache_predicate for
// the direct pool.
func (p *nvPool) serviceRoot(ctx context.Context, addr netip.AddrPort, creds *Credentials) (*nvServiceRoot, *nvErr) {
	if creds == nil {
		return nil, &nvErr{kind: nvInvalidRequest, text: "BMC credentials are required for a direct (non-proxied) connection"}
	}
	bmc := &nvBmc{http: p.http, ep: nvEndpoint(addr, currentProxy(p.proxy, p.dynamic)), creds: creds}
	root, err := newServiceRoot(ctx, bmc)
	if err != nil {
		// A BMC that still wants its password changed refuses even the root;
		// read it anonymously and keep the credentials for the rest.
		if err.kind == nvInvalidResponse && err.status == http.StatusForbidden && strings.Contains(err.text, "PasswordChangeRequired") {
			anon := &nvBmc{http: p.http, ep: bmc.ep}
			root, err = newServiceRoot(ctx, anon)
			if err != nil {
				return nil, err
			}
			anon.creds = creds
		} else {
			return nil, err
		}
	}
	if vendor, _ := root.vendor(); vendor == "HPE" {
		if managers, ok := jArr(jPath(root.root, "Oem", "Hpe"), "Manager"); ok {
			for _, item := range managers {
				mt, ok := jStr(asMap(item), "ManagerType")
				if !ok {
					continue
				}
				if rest, found := strings.CutPrefix(mt, "iLO "); found {
					if n, err := strconv.ParseUint(rest, 10, 16); err == nil && n < 7 {
						root.bmc.connClose = true
					}
				}
				break
			}
		}
	}
	return root, nil
}
