package bmcexplorer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"

	"github.com/NVIDIA/infra-controller/nico-go/internal/explorermodel"
)

// This file ports the BMC account operations the site explorer runs while
// ingesting credentials: crates/credential-rotation/src/bmc_accounts.rs over
// the libredfish branch of crates/bmc-backend/src/accounts.rs (Core's default
// `bmc_backend`), and the error mappers of crates/site-explorer/src/redfish.rs.

type platformErrKind int

const (
	platUnreachable platformErrKind = iota
	platAuth
	platBmc
	platUnsupported
	platUserNotFound
	platNoContent
	platInvalidResponse
)

type authErrKind int

const (
	authCredentialsUnavailable authErrKind = iota
	authInvalidCredentials
	authPasswordChangeRequired
	authInsufficientPrivilege
)

// platformError is bmc_platform::PlatformError, limited to the variants the
// libredfish backend produces.
type platformError struct {
	kind       platformErrKind
	auth       authErrKind
	accountURI *string
	status     uint16
	messageID  *string
	message    string
}

func (e *platformError) Error() string {
	switch e.kind {
	case platUnreachable:
		return "BMC is unreachable"
	case platAuth:
		reason := map[authErrKind]string{
			authCredentialsUnavailable: "BMC credentials are unavailable",
			authInvalidCredentials:     "BMC rejected the credentials",
			authPasswordChangeRequired: "BMC requires a password change",
			authInsufficientPrivilege:  "BMC account lacks the required privilege",
		}[e.auth]
		return "BMC authentication failed: " + reason
	case platBmc:
		suffix := ""
		if e.messageID != nil {
			suffix = " (" + *e.messageID + ")"
		}
		return fmt.Sprintf("BMC request failed with HTTP status %d%s: %s", e.status, suffix, e.message)
	case platUnsupported:
		return "operation is unsupported"
	case platUserNotFound:
		return "BMC user not found: " + e.message
	case platNoContent:
		return "BMC returned no content"
	default:
		return "BMC returned an invalid response: " + e.message
	}
}

// mapMessages is PlatformError::map_messages.
func (e *platformError) mapMessages(f func(string) string) *platformError {
	switch e.kind {
	case platBmc:
		if e.messageID != nil {
			e.messageID = ptr(f(*e.messageID))
		}
		e.message = f(e.message)
	case platInvalidResponse, platUserNotFound:
		e.message = f(e.message)
	}
	return e
}

const redacted = "REDACTED"

// maskAll is carbide_utils::redfish::mask_all: every occurrence of a
// sensitive value becomes REDACTED; overlapping or touching matches merge.
func maskAll(text string, sensitive ...string) string {
	var values []string
	for _, v := range sensitive {
		if v != "" {
			values = append(values, v)
		}
	}
	var b strings.Builder
	copiedUntil := 0
	activeStart, activeEnd, active := 0, 0, false
	for start := 0; start < len(text); start++ {
		end := -1
		for _, v := range values {
			if strings.HasPrefix(text[start:], v) && start+len(v) > end {
				end = start + len(v)
			}
		}
		if end < 0 {
			continue
		}
		switch {
		case active && start <= activeEnd:
			activeEnd = max(activeEnd, end)
		case active:
			b.WriteString(text[copiedUntil:activeStart])
			b.WriteString(redacted)
			copiedUntil = activeEnd
			activeStart, activeEnd = start, end
		default:
			activeStart, activeEnd, active = start, end, true
		}
	}
	if active {
		b.WriteString(text[copiedUntil:activeStart])
		b.WriteString(redacted)
		copiedUntil = activeEnd
	}
	b.WriteString(text[copiedUntil:])
	return b.String()
}

const unrecognizedRedfishErrorResponse = "<unrecognized Redfish error response>"

// redactResponseBody is carbide_utils::redfish::redact_redfish_response_body:
// a JSON body is redacted value by value (and key by key) and re-serialized;
// anything else is masked as text.
func redactResponseBody(body string, sensitive ...string) string {
	var values []string
	for _, v := range sensitive {
		if v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return body
	}
	doc, err := decodeJSON([]byte(body))
	if err != nil {
		trimmed := strings.TrimLeft(body, " \t\r\n"+string(rune(0xFEFF)))
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return unrecognizedRedfishErrorResponse
		}
		return maskAll(body, values...)
	}
	var scalars []any
	for _, v := range values {
		if s, err := decodeJSON([]byte(v)); err == nil {
			switch s.(type) {
			case nil, bool, float64:
				scalars = append(scalars, s)
			}
		}
	}
	changed := false
	doc = redactJSONValue(doc, values, scalars, &changed)
	if !changed {
		// Rust re-checks the raw text for sensitive values hidden by
		// duplicate keys before trusting the parsed document.
		if maskAll(body, values...) == body {
			return body
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return unrecognizedRedfishErrorResponse
	}
	return string(out)
}

func redactJSONValue(v any, values []string, scalars []any, changed *bool) any {
	switch t := v.(type) {
	case string:
		r := maskAll(t, values...)
		if r != t {
			*changed = true
		}
		return r
	case []any:
		for i := range t {
			t[i] = redactJSONValue(t[i], values, scalars, changed)
		}
		return t
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		next := map[string]int{}
		for _, k := range keys {
			rk := maskAll(k, values...)
			if rk != k {
				*changed = true
			}
			val := redactJSONValue(t[k], values, scalars, changed)
			if _, taken := out[rk]; !taken {
				out[rk] = val
				continue
			}
			if next[rk] == 0 {
				next[rk] = 2
			}
			for {
				candidate := fmt.Sprintf("%s_%d", rk, next[rk])
				next[rk]++
				if _, taken := out[candidate]; !taken {
					out[candidate] = val
					break
				}
			}
		}
		return out
	default:
		for _, s := range scalars {
			if s == v {
				*changed = true
				return redacted
			}
		}
		return v
	}
}

// redactPasswords is carbide_redfish::libredfish::redact_passwords.
func redactPasswords(err *lrfError, passwords ...string) *lrfError {
	switch err.kind {
	case lrfHTTPErrorCode, lrfJSONDeserialize:
		err.body = redactResponseBody(err.body, passwords...)
	case lrfGenericError:
		err.text = maskAll(err.text, passwords...)
	}
	return err
}

// platformFromHTTP is PlatformError::from_http_response.
func platformFromHTTP(status int, body string) *platformError {
	switch status {
	case http.StatusUnauthorized:
		return &platformError{kind: platAuth, auth: authInvalidCredentials}
	case http.StatusForbidden:
		if uri, ok := platformPasswordChangeRequired(body); ok {
			return &platformError{kind: platAuth, auth: authPasswordChangeRequired, accountURI: uri}
		}
		return &platformError{kind: platAuth, auth: authInsufficientPrivilege}
	}
	id, msg := redfishErrorDetails(body)
	return &platformError{kind: platBmc, status: uint16(status), messageID: id, message: msg}
}

func errorObject(body string) (jmap, bool) {
	v, err := decodeJSON([]byte(body))
	if err != nil {
		return nil, false
	}
	m := asMap(v)
	if e, ok := m["error"]; ok {
		return asMap(e), true
	}
	return m, true
}

func platformPasswordChangeRequired(body string) (*string, bool) {
	e, ok := errorObject(body)
	if !ok {
		return nil, false
	}
	ext, ok := jArr(e, "@Message.ExtendedInfo")
	if !ok {
		return nil, false
	}
	for _, item := range ext {
		m := asMap(item)
		if id, ok := jStr(m, "MessageId"); !ok || !strings.HasSuffix(id, "PasswordChangeRequired") {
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

func redfishErrorDetails(body string) (*string, string) {
	e, ok := errorObject(body)
	if !ok {
		return nil, body
	}
	var first jmap
	if ext, ok := jArr(e, "@Message.ExtendedInfo"); ok && len(ext) > 0 {
		first = asMap(ext[0])
	}
	text := func(m jmap, key string) *string {
		if s, ok := jStr(m, key); ok && strings.TrimSpace(s) != "" {
			return &s
		}
		return nil
	}
	id := text(first, "MessageId")
	if id == nil {
		id = text(e, "code")
	}
	msg := text(first, "Message")
	if msg == nil {
		msg = text(e, "message")
	}
	if msg == nil {
		return id, body
	}
	return id, *msg
}

// platformFromLrf is carbide_bmc_backend::convert::platform_error.
func platformFromLrf(err *lrfError) *platformError {
	switch err.kind {
	case lrfNoContent:
		return &platformError{kind: platNoContent}
	case lrfUserNotFound:
		return &platformError{kind: platUserNotFound, message: err.text}
	case lrfPasswordChangeRequired:
		return &platformError{kind: platAuth, auth: authPasswordChangeRequired, accountURI: err.accountURI}
	case lrfHTTPErrorCode:
		return platformFromHTTP(err.status, err.body)
	case lrfUnnecessaryOperation:
		return &platformError{kind: platBmc, status: 409, message: err.Error()}
	case lrfNetworkError:
		return &platformError{kind: platUnreachable}
	}
	return &platformError{kind: platInvalidResponse, message: err.Error()}
}

// mapPlatformError is site-explorer's map_platform_error.
func mapPlatformError(err *platformError) *explorermodel.EndpointExplorationError {
	switch err.kind {
	case platUnreachable:
		return explorermodel.ErrUnreachable(ptr(err.Error()))
	case platAuth:
		return explorermodel.ErrUnauthorized(err.Error(), nil, nil)
	case platBmc:
		return explorermodel.ErrRedfish(err.Error(), nil, ptr(err.status))
	}
	return explorermodel.ErrRedfish(err.Error(), nil, nil)
}

// notLicensed: some BMCs answer an unlicensed request with 403 although the
// credentials are valid; that must not count as an auth failure.
func notLicensed(status int, body string) bool {
	return status == http.StatusForbidden && strings.Contains(strings.ToLower(body), "not licensed")
}

// mapRedfishError is site-explorer's map_redfish_error (libredfish errors).
func mapRedfishError(err *lrfError) *explorermodel.EndpointExplorationError {
	switch err.kind {
	case lrfNetworkError:
		details := fmt.Sprintf("url: %s;\nsource: %s;\nerror: %s", err.url, err.source, err)
		switch {
		case isConnectErr(err.source):
			return explorermodel.ErrConnectionRefused(details)
		case isTimeoutErr(err.source):
			return explorermodel.ErrConnectionTimeout(details, 1)
		}
		return explorermodel.ErrUnreachable(&details)
	case lrfHTTPErrorCode:
		code := ptr(uint16(err.status))
		body := ptr(err.body)
		status := httpStatusDisplay(err.status)
		switch {
		case err.status == http.StatusForbidden && strings.Contains(err.url, "FirmwareInventory") && !notLicensed(err.status, err.body):
			return explorermodel.ErrVikingFWInventoryForbidden(
				fmt.Sprintf("HTTP %s at %s - this is a known, intermittent issue for DGX H100 BMCs.", status, err.url), body, code)
		case (err.status == http.StatusUnauthorized || err.status == http.StatusForbidden) && !notLicensed(err.status, err.body):
			return explorermodel.ErrUnauthorized(fmt.Sprintf("HTTP %s %d at %s", status, err.status, err.url), body, code)
		}
		return explorermodel.ErrRedfish(fmt.Sprintf("HTTP %s at %s", status, err.url), body, code)
	case lrfJSONDeserialize:
		return explorermodel.ErrRedfish(fmt.Sprintf("Failed to deserialize data from %s: %s", err.url, err.source), ptr(err.body), nil)
	}
	return explorermodel.ErrRedfish(err.Error(), nil, nil)
}

// redfishOps is the site explorer's RedfishClient: the libredfish-backed
// probes and account operations against one site's BMCs.
type redfishOps struct {
	http  *http.Client
	proxy *HostPortPair
	// dynamic, when set, replaces proxy with the current value of the
	// runtime `bmc_proxy` setting.
	dynamic *ProxySetting
}

func (o *redfishOps) client(bmc netip.AddrPort, creds *Credentials) *lrfClient {
	return &lrfClient{http: o.http, ep: libredfishEndpoint(bmc, currentProxy(o.proxy, o.dynamic)), creds: creds}
}

// anonServiceRoot is the anonymous standard client's get_service_root.
func (o *redfishOps) anonServiceRoot(ctx context.Context, bmc netip.AddrPort) (*lrfServiceRoot, *lrfError) {
	return o.client(bmc, nil).getServiceRoot(ctx)
}

// getRedfishVendor is RedfishClient::get_redfish_vendor.
func (o *redfishOps) getRedfishVendor(ctx context.Context, bmc netip.AddrPort) (RedfishVendor, *explorermodel.EndpointExplorationError) {
	root, err := o.anonServiceRoot(ctx, bmc)
	if err != nil {
		return 0, mapRedfishError(err)
	}
	if v := root.vendor(); v != VendorUnknown {
		return v, nil
	}
	return 0, explorermodel.ErrMissingVendor(root.vendorString())
}

// getRedfishProduct is RedfishClient::get_redfish_product.
func (o *redfishOps) getRedfishProduct(ctx context.Context, bmc netip.AddrPort) (*string, *explorermodel.EndpointExplorationError) {
	root, err := o.anonServiceRoot(ctx, bmc)
	if err != nil {
		return nil, mapRedfishError(err)
	}
	return root.Product, nil
}

// getDpuModelHint is RedfishClient::get_dpu_model_hint.
func (o *redfishOps) getDpuModelHint(ctx context.Context, bmc netip.AddrPort) explorermodel.DpuModel {
	root, err := o.anonServiceRoot(ctx, bmc)
	if err != nil || root.Product == nil {
		return explorermodel.DpuModelUnknown
	}
	return dpuModelFromServiceRootProduct(*root.Product)
}

// dpuModelFromServiceRootProduct is DpuModel::from_service_root_product.
func dpuModelFromServiceRootProduct(product string) explorermodel.DpuModel {
	lower := strings.ToLower(product)
	switch {
	case strings.Contains(lower, "bluefield-2"), strings.Contains(lower, "bluefield 2"):
		return explorermodel.DpuModelBlueField2
	case strings.Contains(lower, "bluefield-3"), strings.Contains(lower, "bluefield 3"):
		return explorermodel.DpuModelBlueField3
	case strings.Contains(lower, "bluefield-4"), strings.Contains(lower, "bluefield 4"):
		return explorermodel.DpuModelBlueField4
	}
	return explorermodel.DpuModelUnknown
}

// dpuDefaultFactoryCredentials is DpuModel::default_factory_credentials.
func dpuDefaultFactoryCredentials(model explorermodel.DpuModel) Credentials {
	if model == explorermodel.DpuModelBlueField4 {
		return Credentials{Username: "admin", Password: "0penBmc"}
	}
	return Credentials{Username: "root", Password: "0penBmc"}
}

// probeVendorNameFromChassis is RedfishClient::probe_vendor_name_from_chassis:
// the first chassis Manufacturer, read with the given credentials.
func (o *redfishOps) probeVendorNameFromChassis(ctx context.Context, bmc netip.AddrPort, creds Credentials) (string, *explorermodel.EndpointExplorationError) {
	c := o.client(bmc, &creds)
	// create_authenticated_redfish_client auto-detects the vendor first.
	if err := c.initVendor(ctx, nil); err != nil {
		return "", mapRedfishError(err)
	}
	ids, err := c.getChassisAll(ctx)
	if err != nil {
		return "", mapRedfishError(err)
	}
	for _, id := range ids {
		chassis, err := c.getChassis(ctx, id)
		if err != nil {
			return "", mapRedfishError(err)
		}
		if m, ok := jStr(chassis, "Manufacturer"); ok {
			return m, nil
		}
	}
	return "", explorermodel.ErrUnsupportedVendor("Unknown")
}

// probeBmcVendor is carbide_redfish::libredfish::probe_bmc_vendor: the
// anonymous service root, else (power shelves) the chassis manufacturer.
func (o *redfishOps) probeBmcVendor(ctx context.Context, bmc netip.AddrPort, creds Credentials) (RedfishVendor, *lrfError) {
	if root, err := o.anonServiceRoot(ctx, bmc); err == nil {
		if v := root.vendor(); v != VendorUnknown {
			return v, nil
		}
	}
	c := o.client(bmc, &creds)
	if err := c.initVendor(ctx, nil); err != nil {
		return 0, err
	}
	ids, err := c.getChassisAll(ctx)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		chassis, err := c.getChassis(ctx, id)
		if err != nil {
			return 0, err
		}
		if m, ok := jStr(chassis, "Manufacturer"); ok {
			lc := strings.ToLower(m)
			if strings.Contains(lc, "lite-on") {
				return VendorLiteOnPowerShelf, nil
			}
			if strings.Contains(lc, "delta") {
				return VendorDeltaPowerShelf, nil
			}
		}
	}
	return 0, &lrfError{kind: lrfMissingVendor}
}

// accounts is LibredfishAccounts: account operations with one set of
// credentials. report is always absent on the exploration paths, so the
// vendor is always probed.
type accounts struct {
	ops   *redfishOps
	bmc   netip.AddrPort
	creds Credentials
}

// connectAccounts is connect_accounts → LibredfishAccounts::new: an empty
// password is "credentials unavailable".
func (o *redfishOps) connectAccounts(bmc netip.AddrPort, creds Credentials) (*accounts, *platformError) {
	if creds.Password == "" {
		return nil, &platformError{kind: platAuth, auth: authCredentialsUnavailable}
	}
	return &accounts{ops: o, bmc: bmc, creds: creds}, nil
}

func (a *accounts) resolveVendor(ctx context.Context) (RedfishVendor, *platformError) {
	v, err := a.ops.probeBmcVendor(ctx, a.bmc, a.creds)
	if err != nil {
		return 0, platformFromLrf(err).mapMessages(func(s string) string { return maskAll(s, a.creds.Password) })
	}
	return v, nil
}

// list is BackendAccounts::list, reduced to its success or failure.
func (a *accounts) list(ctx context.Context) *platformError {
	c := a.ops.client(a.bmc, &a.creds)
	if err := c.getAccounts(ctx); err != nil {
		return platformFromLrf(redactPasswords(err, a.creds.Password))
	}
	return nil
}

// changePassword is BackendAccounts::change_password.
func (a *accounts) changePassword(ctx context.Context, accountUsername, password string) *platformError {
	secrets := []string{password, a.creds.Password}
	c := a.ops.client(a.bmc, &a.creds)
	fail := func(err *lrfError) *platformError { return platformFromLrf(redactPasswords(err, secrets...)) }

	if accountUsername == "service" && a.creds.Username != "service" {
		if err := c.changePasswordByID(ctx, "service", password); err != nil {
			return fail(err)
		}
		return nil
	}
	vendor, perr := a.resolveVendor(ctx)
	if perr != nil {
		return perr
	}
	switch vendor {
	case VendorLenovo:
		if err := c.changePasswordByID(ctx, "1", password); err != nil {
			return fail(err)
		}
	case VendorNvidiaDpu, VendorNvidiaGH200, VendorNvidiaGBSwitch, VendorP3809, VendorLiteOnPowerShelf,
		VendorDeltaPowerShelf, VendorNvidiaGBx00, VendorVeraRubin:
		if err := c.changePasswordByID(ctx, accountUsername, password); err != nil {
			return fail(err)
		}
	case VendorAMI, VendorLenovoAMI, VendorLenovoGB300, VendorGigaComputingAMI:
		err := c.changePassword(ctx, accountUsername, password)
		if err == nil {
			break
		}
		if err.kind != lrfPasswordChangeRequired {
			return fail(err)
		}
		accountID := "2"
		if err.accountURI != nil {
			if i := strings.LastIndexByte(*err.accountURI, '/'); i >= 0 && (*err.accountURI)[i+1:] != "" {
				accountID = (*err.accountURI)[i+1:]
			}
		}
		if err := c.changePasswordByID(ctx, accountID, password); err != nil {
			return fail(err)
		}
	case VendorSupermicro, VendorDell, VendorHpe:
		if err := c.changePassword(ctx, accountUsername, password); err != nil {
			return fail(err)
		}
	case VendorSushy:
	default:
		return platformFromLrf(&lrfError{kind: lrfMissingVendor})
	}
	return nil
}

// applyDefaultPolicy is BackendAccounts::apply_default_policy.
func (a *accounts) applyDefaultPolicy(ctx context.Context, password string) *platformError {
	secrets := []string{password, a.creds.Password}
	fail := func(err *lrfError) *platformError { return platformFromLrf(redactPasswords(err, secrets...)) }
	vendor, perr := a.resolveVendor(ctx)
	if perr != nil {
		return perr
	}
	if vendor == VendorSushy {
		return nil
	}
	c := a.ops.client(a.bmc, &a.creds)
	if err := c.initVendor(ctx, &vendor); err != nil {
		return platformFromLrf(err).mapMessages(func(s string) string { return maskAll(s, a.creds.Password) })
	}
	if vendor == VendorLenovo {
		if err := c.enableIPMIAccountAccess(ctx, "1", password); err != nil {
			return fail(err)
		}
	}
	if err := c.setMachinePasswordPolicy(ctx); err != nil {
		return fail(err)
	}
	return nil
}

// probeBmcCredentials is bmc_accounts::probe_bmc_credentials: list the
// accounts; a BMC that demands a password change still accepted the login.
func (o *redfishOps) probeBmcCredentials(ctx context.Context, bmc netip.AddrPort, creds Credentials, allowForbidden bool) (bool, *platformError) {
	a, err := o.connectAccounts(bmc, creds)
	if err == nil {
		err = a.list(ctx)
	}
	if err == nil {
		return true, nil
	}
	if err.kind == platAuth {
		switch err.auth {
		case authPasswordChangeRequired:
			return true, nil
		case authInsufficientPrivilege:
			return allowForbidden, nil
		case authInvalidCredentials:
			return false, nil
		}
	}
	return false, err
}

// validateBmcRootCredentials is RedfishClient::validate_bmc_root_credentials.
func (o *redfishOps) validateBmcRootCredentials(ctx context.Context, bmc netip.AddrPort, creds Credentials) *explorermodel.EndpointExplorationError {
	ok, err := o.probeBmcCredentials(ctx, bmc, creds, false)
	if err != nil {
		return mapPlatformError(err)
	}
	if !ok {
		return mapPlatformError(&platformError{kind: platAuth, auth: authInvalidCredentials})
	}
	return nil
}

// changeBmcRootPassword is RedfishClient::change_bmc_root_password.
func (o *redfishOps) changeBmcRootPassword(ctx context.Context, bmc netip.AddrPort, current Credentials, newPassword string) *explorermodel.EndpointExplorationError {
	a, err := o.connectAccounts(bmc, current)
	if err == nil {
		err = a.changePassword(ctx, current.Username, newPassword)
	}
	if err != nil {
		return mapPlatformError(err)
	}
	return nil
}

// applyBmcRootPolicy is RedfishClient::apply_bmc_root_policy.
func (o *redfishOps) applyBmcRootPolicy(ctx context.Context, bmc netip.AddrPort, creds Credentials) *explorermodel.EndpointExplorationError {
	a, err := o.connectAccounts(bmc, creds)
	if err == nil {
		err = a.applyDefaultPolicy(ctx, creds.Password)
	}
	if err != nil {
		return mapPlatformError(err)
	}
	return nil
}

// setBmcRootPassword is RedfishClient::set_bmc_root_password: change the
// password, then apply the account policy with the new credentials.
func (o *redfishOps) setBmcRootPassword(ctx context.Context, bmc netip.AddrPort, current Credentials, newPassword string) *explorermodel.EndpointExplorationError {
	if err := o.changeBmcRootPassword(ctx, bmc, current, newPassword); err != nil {
		return err
	}
	return o.applyBmcRootPolicy(ctx, bmc, Credentials{Username: current.Username, Password: newPassword})
}

// setBf4DpuServicePassword is RedfishClient::set_bf4_dpu_service_password.
func (o *redfishOps) setBf4DpuServicePassword(ctx context.Context, bmc netip.AddrPort, root Credentials, newPassword string) *explorermodel.EndpointExplorationError {
	a, err := o.connectAccounts(bmc, root)
	if err == nil {
		err = a.changePassword(ctx, "service", newPassword)
	}
	if err != nil {
		return mapPlatformError(err)
	}
	return nil
}
