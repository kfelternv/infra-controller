package bmcexplorer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

// This file ports the parts of libredfish v0.48.2 (the version Core pins)
// that the site explorer's vendor probe and account operations use, and
// crates/redfish/src/libredfish (the client pool around it).

// RedfishVendor is libredfish::model::service_root::RedfishVendor.
type RedfishVendor int

const (
	VendorLenovo RedfishVendor = iota
	VendorLenovoAMI
	VendorLenovoGB300
	VendorGigaComputingAMI
	VendorDell
	VendorNvidiaDpu
	VendorSupermicro
	VendorAMI
	VendorHpe
	VendorNvidiaGH200
	VendorNvidiaGBx00
	VendorVeraRubin
	VendorNvidiaGBSwitch
	VendorP3809
	VendorLiteOnPowerShelf
	VendorDeltaPowerShelf
	VendorSushy
	VendorUnknown
)

var redfishVendorNames = []string{
	"Lenovo", "LenovoAMI", "LenovoGB300", "GigaComputingAMI", "Dell", "NvidiaDpu", "Supermicro", "AMI", "Hpe",
	"NvidiaGH200", "NvidiaGBx00", "VeraRubin", "NvidiaGBSwitch", "P3809", "LiteOnPowerShelf", "DeltaPowerShelf",
	"Sushy", "Unknown",
}

// String is the Rust Display (the variant name).
func (v RedfishVendor) String() string {
	if int(v) < len(redfishVendorNames) {
		return redfishVendorNames[v]
	}
	return "Unknown"
}

type lrfErrKind int

const (
	lrfNetworkError lrfErrKind = iota
	lrfHTTPErrorCode
	lrfJSONDeserialize
	lrfNoContent
	lrfUnnecessaryOperation
	lrfMissingKey
	lrfInvalidKeyType
	lrfUserNotFound
	lrfMissingVendor
	lrfPasswordChangeRequired
	lrfGenericError
	// lrfTypeMismatch carries its full Display text in text.
	lrfTypeMismatch
)

// lrfError is libredfish::RedfishError, limited to the variants these paths
// can produce.
type lrfError struct {
	kind   lrfErrKind
	url    string
	status int
	body   string
	source error
	// text is the variant payload: the key for MissingKey/InvalidKeyType, the
	// user for UserNotFound, the message for GenericError.
	text         string
	expectedType string
	accountURI   *string
}

func (e *lrfError) Error() string {
	switch e.kind {
	case lrfNetworkError:
		return fmt.Sprintf("Network error talking to BMC at %s. %s", e.url, e.source)
	case lrfHTTPErrorCode:
		return fmt.Sprintf("HTTP %s at %s: %s", httpStatusDisplay(e.status), e.url, e.body)
	case lrfJSONDeserialize:
		return fmt.Sprintf("Could not deserialize response from %s. Body: %s. %s", e.url, e.body, e.source)
	case lrfNoContent:
		return "Remote returned empty body"
	case lrfUnnecessaryOperation:
		return "UnnecessaryOperation such as trying to turn on a machine that is already on."
	case lrfMissingKey:
		return fmt.Sprintf("Missing key %s in JSON at %s", e.text, e.url)
	case lrfInvalidKeyType:
		return fmt.Sprintf("Key %s should be %s at %s", e.text, e.expectedType, e.url)
	case lrfUserNotFound:
		return fmt.Sprintf("Could not find user with UserName matching '%s'", e.text)
	case lrfMissingVendor:
		return "Could not identify BMC vendor"
	case lrfPasswordChangeRequired:
		return "Password change required"
	case lrfTypeMismatch:
		return e.text
	default:
		return "Error: " + e.text
	}
}

func (e *lrfError) Unwrap() error { return e.source }

func lrfGeneric(msg string) *lrfError { return &lrfError{kind: lrfGenericError, text: msg} }

// libredfish's client defaults, which Core's pool does not override.
const (
	lrfConnectTimeout = 10 * time.Second
	lrfTimeout        = 60 * time.Second
)

// lrfClient is libredfish's RedfishHttpClient plus the RedfishStandard state
// built on it.
type lrfClient struct {
	http *http.Client
	ep   endpoint
	// creds is nil for an anonymous client.
	creds *Credentials

	vendor    *RedfishVendor
	systemID  string
	managerID string
}

func (c *lrfClient) isAnonymous() bool { return c.creds == nil }

func (c *lrfClient) url(api string) string {
	return "https://" + c.ep.authority() + "/redfish/v1/" + api
}

// rawReq is RedfishHttpClient::_req: one request, the response body as text.
func (c *lrfClient) rawReq(ctx context.Context, method, api string, body any, timeout time.Duration, ifMatch, anonymous bool) (int, []byte, *lrfError) {
	url := c.url(api)
	var reader io.Reader
	if body != nil {
		enc, err := json.Marshal(body)
		if err != nil {
			return 0, nil, lrfGeneric(fmt.Sprintf("Could not serialize request body for %s. %s", url, err))
		}
		reader = bytes.NewReader(enc)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if ifMatch {
		req.Header.Set("If-Match", "*")
	}
	if c.ep.forwarded != "" {
		req.Header.Set("Forwarded", c.ep.forwarded)
	}
	if c.creds != nil && !anonymous {
		req.SetBasicAuth(c.creds.Username, c.creds.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return 0, nil, &lrfError{kind: lrfUnnecessaryOperation}
	}
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, &lrfError{kind: lrfNetworkError, url: url, source: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusForbidden && len(text) > 0 {
			if uri, ok := libredfishPasswordChangeRequired(text); ok {
				return 0, nil, &lrfError{kind: lrfPasswordChangeRequired, accountURI: uri}
			}
		}
		return 0, nil, &lrfError{kind: lrfHTTPErrorCode, url: url, status: resp.StatusCode, body: string(text)}
	}
	return resp.StatusCode, text, nil
}

// libredfishPasswordChangeRequired is _req's 403 inspection. libredfish
// deserializes its `model::error::Error` there: `error` with a `code`, a
// `message` and an "@Message.ExtendedInfo" list whose entries all carry a
// MessageId; anything else is an ordinary HTTP error.
func libredfishPasswordChangeRequired(body []byte) (*string, bool) {
	v, err := decodeJSON(body)
	if err != nil {
		return nil, false
	}
	e := jObj(asMap(v), "error")
	if e == nil {
		return nil, false
	}
	ext, ok := jArr(e, "@Message.ExtendedInfo")
	if !ok {
		return nil, false
	}
	for _, item := range ext {
		m := asMap(item)
		id, _ := jStr(m, "MessageId")
		if !strings.HasSuffix(id, "PasswordChangeRequired") {
			continue
		}
		if args, ok := jArr(m, "MessageArgs"); ok && len(args) > 0 {
			if s, ok := args[0].(string); ok {
				return &s, true
			}
		}
		return nil, true
	}
	return nil, false
}

// req is RedfishHttpClient::req: a network error that is not a timeout is
// retried once (libredfish retries mutations too, its default).
func (c *lrfClient) req(ctx context.Context, method, api string, body any, timeout time.Duration, ifMatch, anonymous bool) (int, []byte, *lrfError) {
	status, text, err := c.rawReq(ctx, method, api, body, timeout, ifMatch, anonymous)
	if err != nil && err.kind == lrfNetworkError && !isTimeoutErr(err.source) {
		return c.rawReq(ctx, method, api, body, timeout, ifMatch, anonymous)
	}
	return status, text, err
}

// get is RedfishHttpClient::get into a JSON object. An empty body is
// NoContent; a body that is not a JSON object is a deserialize error.
func (c *lrfClient) get(ctx context.Context, api string) (jmap, *lrfError) {
	return c.getAs(ctx, api, false)
}

func (c *lrfClient) getAs(ctx context.Context, api string, anonymous bool) (jmap, *lrfError) {
	_, text, err := c.req(ctx, http.MethodGet, api, nil, 0, false, anonymous)
	if err != nil {
		return nil, err
	}
	if len(text) == 0 {
		return nil, &lrfError{kind: lrfNoContent}
	}
	return c.decodeObject(api, text)
}

func (c *lrfClient) decodeObject(api string, text []byte) (jmap, *lrfError) {
	v, jerr := decodeJSON(text)
	if jerr == nil {
		if m, ok := v.(map[string]any); ok {
			return m, nil
		}
		jerr = fmt.Errorf("invalid type: expected a map")
	}
	return nil, &lrfError{kind: lrfJSONDeserialize, url: c.url(api), body: string(text), source: jerr}
}

// patch is RedfishHttpClient::patch.
func (c *lrfClient) patch(ctx context.Context, api string, body any) *lrfError {
	_, text, err := c.req(ctx, http.MethodPatch, api, body, 0, false, false)
	if err != nil {
		return err
	}
	if len(text) > 0 {
		if _, err := c.decodeObject(api, text); err != nil {
			return err
		}
	}
	return nil
}

// patchWithIfMatch is RedfishHttpClient::patch_with_if_match: `If-Match: *`
// and only 204 counts as success.
func (c *lrfClient) patchWithIfMatch(ctx context.Context, api string, body any) *lrfError {
	status, text, err := c.req(ctx, http.MethodPatch, api, body, 60*time.Second, true, false)
	if err != nil {
		return err
	}
	var decoded jmap
	if len(text) > 0 {
		if decoded, err = c.decodeObject(api, text); err != nil {
			return err
		}
	}
	if status == http.StatusNoContent {
		return nil
	}
	return &lrfError{kind: lrfHTTPErrorCode, url: api, status: status, body: rustDebugJSONMap(decoded)}
}

// rustDebugJSONMap approximates `{:?}` of a HashMap<String, serde_json::Value>
// (Rust's order is random; keys are sorted here).
func rustDebugJSONMap(m jmap) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v, _ := json.Marshal(m[k])
		parts = append(parts, rustDebugStr(k)+": "+string(v))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// lrfServiceRoot is libredfish's model::service_root::ServiceRoot, as far as
// the vendor logic reads it.
type lrfServiceRoot struct {
	ID      *string
	Name    *string
	Product *string
	Vendor  *string
	// OemKeys keeps the document order of the Oem object's keys.
	OemKeys []string
}

// decodeServiceRoot applies the typed model's requirements: RedfishVersion is
// a required string and the scalar members must be strings when present.
func (c *lrfClient) decodeServiceRoot(api string, text []byte, m jmap) (*lrfServiceRoot, *lrfError) {
	fail := func(msg string) (*lrfServiceRoot, *lrfError) {
		return nil, &lrfError{kind: lrfJSONDeserialize, url: c.url(api), body: string(text), source: fmt.Errorf("%s", msg)}
	}
	if v, ok := m["RedfishVersion"]; !ok {
		return fail("missing field `RedfishVersion`")
	} else if _, ok := v.(string); !ok {
		return fail("invalid type for `RedfishVersion`, expected a string")
	}
	root := &lrfServiceRoot{}
	for key, dst := range map[string]**string{"Id": &root.ID, "Name": &root.Name, "Product": &root.Product, "Vendor": &root.Vendor} {
		v, ok := m[key]
		if !ok || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return fail("invalid type for `" + key + "`, expected a string")
		}
		*dst = &s
	}
	if oem, ok := m["Oem"]; ok && oem != nil {
		if _, ok := oem.(map[string]any); !ok {
			return fail("invalid type for `Oem`, expected a map")
		}
		root.OemKeys = objectKeysInOrder(text, "Oem")
	}
	return root, nil
}

// objectKeysInOrder returns the keys of the top-level member `member` (an
// object) in document order.
func objectKeysInOrder(doc []byte, member string) []string {
	dec := json.NewDecoder(bytes.NewReader(doc))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil
		}
		key, _ := t.(string)
		if key != member {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return nil
			}
			continue
		}
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			return nil
		}
		var keys []string
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return keys
			}
			k, _ := t.(string)
			keys = append(keys, k)
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return keys
			}
		}
		return keys
	}
	return nil
}

// vendorString is ServiceRoot::vendor_string. libredfish takes "the first"
// key of a HashMap, which is arbitrary in Rust; the first key in document
// order is used here.
func (r *lrfServiceRoot) vendorString() *string {
	if r.Vendor != nil {
		return r.Vendor
	}
	if len(r.OemKeys) > 0 {
		return &r.OemKeys[0]
	}
	for _, s := range []*string{r.ID, r.Name} {
		if s == nil {
			continue
		}
		lower := strings.ToLower(*s)
		if strings.Contains(lower, "sushy") || strings.Contains(lower, "redvirt") {
			return ptr("Sushy")
		}
	}
	return nil
}

func (r *lrfServiceRoot) hasAmiBmc() bool {
	return slices.ContainsFunc(r.OemKeys, func(k string) bool { return strings.ToLower(k) == "ami" })
}

// vendor is ServiceRoot::vendor (which never returns None).
func (r *lrfServiceRoot) vendor() RedfishVendor {
	product := ""
	if r.Product != nil {
		product = *r.Product
	}
	if r.Product != nil && product == "VR NVL72" {
		return VendorVeraRubin
	}
	v := "Unknown"
	if s := r.vendorString(); s != nil {
		v = *s
	}
	switch strings.ToLower(v) {
	case "ami":
		return VendorAMI
	case "giga computing":
		return VendorGigaComputingAMI
	case "dell":
		return VendorDell
	case "hpe":
		return VendorHpe
	case "lenovo":
		if r.hasAmiBmc() {
			return VendorLenovoAMI
		}
		return VendorLenovo
	case "nvidia":
		switch product {
		case "P3809":
			return VendorP3809
		case "GB200 NVL", "GB BMC":
			return VendorNvidiaGBx00
		}
		return VendorNvidiaDpu
	case "wiwynn":
		return VendorNvidiaGBx00
	case "supermicro":
		if product == "GB NVL" {
			return VendorNvidiaGBx00
		}
		return VendorSupermicro
	case "lite-on technology corp.":
		return VendorLiteOnPowerShelf
	case "delta electronics inc.":
		return VendorDeltaPowerShelf
	case "sushy", "contoso", "redvirt":
		return VendorSushy
	}
	return VendorUnknown
}

// fetchServiceRoot GETs "" (the service root) and decodes it.
func (c *lrfClient) fetchServiceRoot(ctx context.Context, anonymous bool) (*lrfServiceRoot, *lrfError) {
	_, text, err := c.req(ctx, http.MethodGet, "", nil, 0, false, anonymous)
	if err != nil {
		return nil, err
	}
	if len(text) == 0 {
		return nil, &lrfError{kind: lrfNoContent}
	}
	m, err := c.decodeObject("", text)
	if err != nil {
		return nil, err
	}
	return c.decodeServiceRoot("", text, m)
}

// getServiceRoot is RedfishStandard::get_service_root: an authenticated
// client backfills a missing Vendor from the first chassis Manufacturer.
func (c *lrfClient) getServiceRoot(ctx context.Context) (*lrfServiceRoot, *lrfError) {
	root, err := c.fetchServiceRoot(ctx, false)
	if err != nil {
		return nil, err
	}
	if root.Vendor == nil && !c.isAnonymous() {
		ids, err := c.getChassisAll(ctx)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			chassis, err := c.getChassis(ctx, id)
			if err != nil {
				continue
			}
			if m, ok := jStr(chassis, "Manufacturer"); ok {
				root.Vendor = &m
				break
			}
		}
	}
	if c.vendor != nil && *c.vendor == VendorGigaComputingAMI {
		root.Vendor = ptr("Giga Computing")
	}
	return root, nil
}

// getMembers is RedfishStandard::get_members: the "@odata.id" of every
// member, as written.
func (c *lrfClient) getMembers(ctx context.Context, api string) ([]string, *lrfError) {
	body, err := c.get(ctx, api)
	if err != nil {
		return nil, err
	}
	raw, ok := body["Members"]
	if !ok {
		return nil, &lrfError{kind: lrfMissingKey, text: "Members", url: api}
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, &lrfError{kind: lrfInvalidKeyType, text: "Members", expectedType: "alloc::vec::Vec<libredfish::model::ODataId>", url: api}
	}
	ids := make([]string, 0, len(arr))
	for _, item := range arr {
		id, ok := jStr(asMap(item), "@odata.id")
		if !ok {
			return nil, &lrfError{kind: lrfInvalidKeyType, text: "Members", expectedType: "alloc::vec::Vec<libredfish::model::ODataId>", url: api}
		}
		// ODataId::odata_id_get: whatever follows the last '/'.
		ids = append(ids, id[strings.LastIndexByte(id, '/')+1:])
	}
	return ids, nil
}

func (c *lrfClient) getChassisAll(ctx context.Context) ([]string, *lrfError) {
	return c.getMembers(ctx, "Chassis/")
}

func (c *lrfClient) getChassis(ctx context.Context, id string) (jmap, *lrfError) {
	return c.get(ctx, "Chassis/"+id)
}

// memberIDs is the Systems/Managers member handling: the last segment of
// each member's odata id, "1" when the collection is empty.
func (c *lrfClient) memberIDs(api string, body jmap) ([]string, *lrfError) {
	arr, _ := jArr(body, "Members")
	if len(arr) == 0 {
		return []string{"1"}, nil
	}
	ids := make([]string, 0, len(arr))
	for _, item := range arr {
		id, _ := jStr(asMap(item), "@odata.id")
		ids = append(ids, lastSegment(strings.Trim(id, "/")))
	}
	return ids, nil
}

// getSystems is RedfishStandard::get_systems: a 404 means the DMTF default
// system "1".
func (c *lrfClient) getSystems(ctx context.Context) ([]string, *lrfError) {
	body, err := c.get(ctx, "Systems/")
	if err != nil {
		if err.kind == lrfHTTPErrorCode && err.status == http.StatusNotFound {
			return []string{"1"}, nil
		}
		return nil, err
	}
	return c.memberIDs("Systems/", body)
}

func (c *lrfClient) getManagers(ctx context.Context) ([]string, *lrfError) {
	body, err := c.get(ctx, "Managers/")
	if err != nil {
		return nil, err
	}
	return c.memberIDs("Managers/", body)
}

// initVendor is RedfishClientPool::create_client_impl: resolve the system and
// manager ids and the final vendor. vendor nil means auto-detect.
func (c *lrfClient) initVendor(ctx context.Context, vendor *RedfishVendor) *lrfError {
	root, err := c.getServiceRoot(ctx)
	if err != nil {
		return err
	}
	var v RedfishVendor
	if vendor != nil {
		v = *vendor
	} else {
		v = root.vendor()
	}
	managers, err := c.getManagers(ctx)
	if err != nil {
		return err
	}
	if len(managers) == 0 {
		return lrfGeneric("No managers found in service root")
	}
	managerID := managers[0]
	chassis, err := c.getChassisAll(ctx)
	if err != nil {
		return err
	}
	if v != VendorDeltaPowerShelf {
		systems, err := c.getSystems(ctx)
		if err != nil {
			return err
		}
		if len(systems) == 0 {
			return lrfGeneric("No systems found in service root")
		}
		preferred := systems[0]
		if slices.Contains(systems, "System_0") {
			preferred = "System_0"
		}
		probe := []string{preferred}
		for _, id := range systems {
			if id != preferred {
				probe = append(probe, id)
			}
		}
		var withBios jmap
		for _, id := range probe {
			// if_system_has_bios: any fetch error means "no BIOS here".
			system, err := c.get(ctx, "Systems/"+id)
			if err == nil && jHas(system, "Bios") {
				withBios = system
				break
			}
		}
		if withBios != nil {
			if managedBy, ok := jArr(jObj(withBios, "Links"), "ManagedBy"); ok && len(managedBy) > 0 {
				if id, ok := jStr(asMap(managedBy[0]), "@odata.id"); ok {
					managerID = lastSegment(strings.Trim(id, "/"))
				}
			}
			c.systemID, _ = jStr(withBios, "Id")
		} else {
			c.systemID = preferred
		}
	}
	c.managerID = managerID

	switch v {
	case VendorP3809:
		if slices.Contains(chassis, "MGX_NVSwitch_0") {
			v = VendorNvidiaGBSwitch
		} else {
			v = VendorNvidiaGH200
		}
	case VendorAMI:
		if v, err = c.refineAmiVendor(ctx); err != nil {
			return err
		}
	}
	c.vendor = &v
	return nil
}

// refineAmiVendor keeps known Viking systems as AMI and detects Lenovo GB300.
func (c *lrfClient) refineAmiVendor(ctx context.Context) (RedfishVendor, *lrfError) {
	if c.systemID == "DGX" && c.managerID == "BMC" {
		return VendorAMI, nil
	}
	systems, err := c.getSystems(ctx)
	if err != nil {
		return 0, err
	}
	isLenovo, isGb300 := false, false
	for _, id := range systems {
		system, err := c.get(ctx, "Systems/"+id)
		if err != nil {
			return 0, err
		}
		if m, _ := jStr(system, "Manufacturer"); strings.Contains(m, "Lenovo") {
			isLenovo = true
		}
		if m, _ := jStr(system, "Model"); strings.Contains(m, "GB300") {
			isGb300 = true
		}
		if isLenovo && isGb300 {
			return VendorLenovoGB300, nil
		}
	}
	return VendorAMI, nil
}

// amiFlavor is RedfishStandard::set_vendor(AMI)'s choice of client.
type amiFlavor int

const (
	amiPlain amiFlavor = iota
	amiViking
	amiGiga
)

func (c *lrfClient) amiFlavor(ctx context.Context) amiFlavor {
	if c.systemID == "DGX" && c.managerID == "BMC" {
		return amiViking
	}
	system, err := c.get(ctx, "Systems/"+c.systemID)
	if err == nil {
		if m, ok := jStr(system, "Manufacturer"); ok && strings.EqualFold(m, "Giga Computing") {
			return amiGiga
		}
	}
	return amiPlain
}

// setMachinePasswordPolicy is each vendor client's
// set_machine_password_policy.
func (c *lrfClient) setMachinePasswordPolicy(ctx context.Context) *lrfError {
	zero := map[string]any{"AccountLockoutThreshold": 0, "AccountLockoutDuration": 0, "AccountLockoutCounterResetAfter": 0}
	vendor := VendorUnknown
	if c.vendor != nil {
		vendor = *c.vendor
	}
	switch vendor {
	case VendorAMI:
		if c.amiFlavor(ctx) == amiViking {
			return c.patchWithIfMatch(ctx, "AccountService", map[string]any{
				"AccountLockoutThreshold":           4,
				"AccountLockoutDuration":            20,
				"AccountLockoutCounterResetAfter":   20,
				"AccountLockoutCounterResetEnabled": true,
				"AuthFailureLoggingThreshold":       2,
			})
		}
		return c.patchWithIfMatch(ctx, "AccountService", zero)
	case VendorLenovoAMI, VendorLenovoGB300, VendorGigaComputingAMI:
		return c.patchWithIfMatch(ctx, "AccountService", zero)
	case VendorDell, VendorNvidiaDpu, VendorSushy:
		return nil
	case VendorLenovo:
		return c.patch(ctx, "AccountService", map[string]any{
			"AccountLockoutThreshold": 0,
			"AccountLockoutDuration":  60,
			"Oem": map[string]any{"Lenovo": map[string]any{
				"PasswordExpirationPeriodDays":       0,
				"PasswordChangeOnFirstAccess":        false,
				"MinimumPasswordChangeIntervalHours": 0,
				"MinimumPasswordReuseCycle":          0,
				"PasswordExpirationWarningPeriod":    0,
			}},
		})
	case VendorHpe:
		return c.patch(ctx, "AccountService", map[string]any{
			"Oem": map[string]any{"Hpe": map[string]any{
				"AuthFailureDelayTimeSeconds": 2,
				"AuthFailureLoggingThreshold": 0,
				"AuthFailuresBeforeDelay":     0,
				"EnforcePasswordComplexity":   false,
			}},
		})
	case VendorLiteOnPowerShelf, VendorDeltaPowerShelf, VendorNvidiaGBSwitch:
		return c.patch(ctx, "AccountService", map[string]any{"AccountLockoutThreshold": 10, "AccountLockoutDuration": 600})
	case VendorNvidiaGBx00, VendorVeraRubin:
		return c.patch(ctx, "AccountService", map[string]any{"AccountLockoutThreshold": 4, "AccountLockoutDuration": 600})
	case VendorNvidiaGH200:
		return c.patch(ctx, "AccountService", map[string]any{"AccountLockoutThreshold": 0, "AccountLockoutDuration": 600})
	}
	// Supermicro and the standard client.
	return c.patch(ctx, "AccountService", zero)
}

// enableIPMIAccountAccess is the Lenovo client's enable_ipmi_account_access.
func (c *lrfClient) enableIPMIAccountAccess(ctx context.Context, accountID, password string) *lrfError {
	api := "AccountService/Accounts/" + accountID
	account, err := c.get(ctx, api)
	if err != nil {
		return err
	}
	raw, ok := account["AccountTypes"]
	if !ok {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return &lrfError{kind: lrfInvalidKeyType, text: "AccountTypes", expectedType: "alloc::vec::Vec<alloc::string::String>", url: api}
	}
	types := make([]string, 0, len(arr)+1)
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return &lrfError{kind: lrfInvalidKeyType, text: "AccountTypes", expectedType: "alloc::vec::Vec<alloc::string::String>", url: api}
		}
		types = append(types, s)
	}
	if slices.Contains(types, "IPMI") {
		return nil
	}
	types = append(types, "IPMI")
	return c.patch(ctx, api, map[string]any{"Password": password, "AccountTypes": types})
}

// changePasswordByID is RedfishStandard::change_password_by_id: AMI-family
// BMCs need `If-Match`, decided from the service root (anonymous first).
func (c *lrfClient) changePasswordByID(ctx context.Context, accountID, newPassword string) *lrfError {
	api := "AccountService/Accounts/" + accountID
	root, err := c.fetchServiceRoot(ctx, true)
	if err != nil || root.vendor() == VendorUnknown {
		if root, err = c.getServiceRoot(ctx); err != nil {
			return err
		}
	}
	body := map[string]any{"Password": newPassword}
	switch root.vendor() {
	case VendorAMI, VendorLenovoAMI, VendorLenovoGB300, VendorGigaComputingAMI:
		return c.patchWithIfMatch(ctx, api, body)
	}
	return c.patch(ctx, api, body)
}

// changePassword is RedfishStandard::change_password: find the account by
// UserName, then change it by id.
func (c *lrfClient) changePassword(ctx context.Context, user, newPassword string) *lrfError {
	ids, err := c.getMembers(ctx, "AccountService/Accounts")
	if err != nil {
		return err
	}
	for _, id := range ids {
		account, err := c.get(ctx, "AccountService/Accounts/"+id)
		if err != nil {
			return err
		}
		name, ok := jStr(account, "UserName")
		if !ok {
			return &lrfError{kind: lrfJSONDeserialize, url: c.url("AccountService/Accounts/" + id), source: fmt.Errorf("missing field `UserName`")}
		}
		if name != user {
			continue
		}
		accountID, ok := jStr(account, "Id")
		if !ok {
			return &lrfError{kind: lrfUserNotFound, text: user + " has no ID field"}
		}
		return c.changePasswordByID(ctx, accountID, newPassword)
	}
	return &lrfError{kind: lrfUserNotFound, text: user}
}

// getAccounts is RedfishStandard::get_accounts, as far as its callers need:
// they only test success. libredfish expands the collection with
// `$expand=.($levels=1)` and insists on a well-formed collection of
// ManagerAccount; members that do not decode are skipped, as in libredfish.
func (c *lrfClient) getAccounts(ctx context.Context) *lrfError {
	api := "AccountService/Accounts?$expand=.($levels=1)"
	body, err := c.get(ctx, api)
	if err != nil {
		return err
	}
	extractString := func(key string) (string, *lrfError) {
		v, ok := body[key]
		if !ok {
			return "", &lrfError{kind: lrfMissingKey, text: key, url: api}
		}
		s, ok := v.(string)
		if !ok {
			return "", &lrfError{kind: lrfInvalidKeyType, text: key, expectedType: "alloc::string::String", url: api}
		}
		return s, nil
	}
	otype, err := extractString("@odata.type")
	if err != nil {
		return err
	}
	if !strings.HasSuffix(otype, "Collection") {
		return &lrfError{kind: lrfTypeMismatch, text: fmt.Sprintf("Expected type: Collection, actual: %s. Resource type: , resource uri: %s", otype, api)}
	}
	members, ok := body["Members"]
	if !ok {
		return &lrfError{kind: lrfMissingKey, text: "Members", url: api}
	}
	if _, err := extractString("Name"); err != nil {
		return err
	}
	if _, ok := body["Members@odata.count"]; !ok {
		return &lrfError{kind: lrfMissingKey, text: "Members@odata.count", url: api}
	}
	if _, ok := jInt(body, "Members@odata.count"); !ok {
		return &lrfError{kind: lrfInvalidKeyType, text: "Members@odata.count", expectedType: "i32", url: api}
	}
	if _, err := extractString("@odata.id"); err != nil {
		return err
	}
	actual := otype
	if i := strings.LastIndexByte(otype, '.'); i >= 0 {
		actual = otype[i+1:]
	}
	actual = strings.ReplaceAll(actual, "Collection", "")
	if actual != "ManagerAccount" {
		return &lrfError{kind: lrfTypeMismatch, text: fmt.Sprintf("Expected type: ManagerAccount, actual: %s. Resource type: %s, resource uri: %s", actual, otype, api)}
	}
	if _, ok := members.([]any); !ok {
		raw, _ := json.Marshal(members)
		return lrfGeneric("json value is not an Array. " + string(raw))
	}
	return nil
}
