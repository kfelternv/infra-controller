package explorermodel

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// One row per Rust variant. `json` is the serde output written out from the
// enum definition (internally tagged by `Type`; only the variants carrying
// `rename_all = "PascalCase"` have PascalCase fields). `display` is the
// thiserror message. Code, predicates and mitigation group are the rows of
// the Rust test `endpoint_exploration_error_behavior_is_stable`.
func TestEndpointExplorationErrorVariants(t *testing.T) {
	code := func(c uint16) *uint16 { return &c }
	type row struct {
		name         string
		err          *EndpointExplorationError
		json         string
		display      string
		code         string
		unauthorized bool
		unreachable  bool
		redfish      bool
		count        *uint32
		group        string // "" = no mitigation
	}
	rows := []row{
		{name: "connection timeout", err: ErrConnectionTimeout("timeout", 1),
			json:    `{"Type":"ConnectionTimeout","Details":"timeout","ConsecutiveCount":1}`,
			display: `site-explorer timed out communicating with the endpoint: "timeout"`,
			code:    "NICO-SITEEXPLORER-100", unreachable: true, group: "network"},
		{name: "connection refused", err: ErrConnectionRefused("refused"),
			json:    `{"Type":"ConnectionRefused","Details":"refused"}`,
			display: `the connection to the endpoint was refused: "refused"`,
			code:    "NICO-SITEEXPLORER-101", unreachable: true, group: "network"},
		{name: "unreachable", err: ErrUnreachable(sp("network")),
			json:    `{"Type":"Unreachable","Details":"network"}`,
			display: `the endpoint was not reachable due to a generic network issue: Some("network")`,
			code:    "NICO-SITEEXPLORER-102", unreachable: true, group: "network"},
		{name: "unsupported vendor", err: ErrUnsupportedVendor("unknown"),
			json:    `{"Type":"UnsupportedVendor","vendor":"unknown"}`,
			display: `redfish vendor 'unknown' not supported`,
			code:    "NICO-SITEEXPLORER-120", group: "hcl"},
		{name: "missing redfish", err: ErrMissingRedfish(nil),
			json:    `{"Type":"MissingRedfish","uri":null}`,
			display: `endpoint is not a BMC with redfish support at the specified URI`,
			code:    "NICO-SITEEXPLORER-121"},
		{name: "missing vendor", err: ErrMissingVendor(nil),
			json:    `{"Type":"MissingVendor","observed":null}`,
			display: `BMC ServiceRoot (/redfish/v1) did not report a recognized vendor (observed vendor/oem = None); an empty value usually means the BMC is still initializing and exploration will retry`,
			code:    "NICO-SITEEXPLORER-122", group: "hcl"},
		{name: "redfish error", err: ErrRedfish("request failed", nil, code(500)),
			json:    `{"Type":"RedfishError","Details":"request failed","ResponseBody":null,"ResponseCode":500}`,
			display: `error while performing redfish request: request failed: None (response code: Some(500))`,
			code:    "NICO-SITEEXPLORER-130", redfish: true},
		{name: "DGX firmware inventory forbidden", err: ErrVikingFWInventoryForbidden("forbidden", nil, code(403)),
			json:    `{"Type":"VikingFWInventoryForbiddenError","Details":"forbidden","ResponseBody":null,"ResponseCode":403}`,
			display: `DGX H100 firmware inventory request was forbidden: forbidden`,
			code:    "NICO-SITEEXPLORER-131", group: "dgx"},
		{name: "unauthorized", err: ErrUnauthorized("unauthorized", sp("body"), code(401)),
			json:    `{"Type":"Unauthorized","Details":"unauthorized","ResponseBody":"body","ResponseCode":401}`,
			display: `unauthorized: unauthorized`,
			code:    "NICO-SITEEXPLORER-140", unauthorized: true, group: "credentials"},
		{name: "missing credentials", err: ErrMissingCredentials("bmc", "missing"),
			json:    `{"Type":"MissingCredentials","key":"bmc","cause":"missing"}`,
			display: `missing credential bmc`,
			code:    "NICO-SITEEXPLORER-141", group: "credentials"},
		{name: "secrets engine", err: ErrSecretsEngine("unavailable"),
			json:    `{"Type":"SecretsEngineError","cause":"unavailable"}`,
			display: `secrets engine error occurred: unavailable`,
			code:    "NICO-SITEEXPLORER-142", group: "credentials"},
		{name: "set credentials", err: ErrSetCredentials("bmc", "failed"),
			json:    `{"Type":"SetCredentials","key":"bmc","cause":"failed"}`,
			display: `failed setting credential bmc: failed`,
			code:    "NICO-SITEEXPLORER-143", group: "credentials"},
		{name: "avoid lockout", err: ErrAvoidLockout(),
			json:    `{"Type":"AvoidLockout"}`,
			display: `site explorer will not explore this endpoint to avoid lockout: it could not login previously`,
			code:    "NICO-SITEEXPLORER-144", unauthorized: true, group: "credentials"},
		{name: "intermittent unauthorized", err: ErrIntermittentUnauthorized("temporary unauthorized response", nil, code(401), 3),
			json:    `{"Type":"IntermittentUnauthorized","Details":"temporary unauthorized response","ResponseBody":null,"ResponseCode":401,"ConsecutiveCount":3}`,
			display: `intermittent unauthorized error (attempt 3): temporary unauthorized response`,
			code:    "NICO-SITEEXPLORER-145", count: Ptr(uint32(3)), group: "intermittent"},
		{name: "other", err: ErrOther("unexpected"),
			json:    `{"Type":"Other","Details":"unexpected"}`,
			display: `error: unexpected`,
			code:    "NICO-SITEEXPLORER-199"},
		{name: "invalid DPU BIOS response", err: ErrInvalidDpuRedfishBiosResponse("attributes not ready", nil, nil),
			json:    `{"Type":"InvalidDpuRedfishBiosResponse","Details":"attributes not ready","ResponseBody":null,"ResponseCode":null}`,
			display: `invalid redfish response for DPU BIOS: attributes not ready`,
			code:    "NICO-DPU-134", redfish: true, group: "dpu"},
	}
	groupText := map[string]string{}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if got := mustMarshal(t, r.err); got != r.json {
				t.Fatalf("encode\n got: %s\nwant: %s", got, r.json)
			}
			var back EndpointExplorationError
			if err := json.Unmarshal([]byte(r.json), &back); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !reflect.DeepEqual(&back, r.err) {
				t.Fatalf("decode\n got: %#v\nwant: %#v", back, *r.err)
			}
			if got := r.err.Error(); got != r.display {
				t.Fatalf("display\n got: %s\nwant: %s", got, r.display)
			}
			if got := r.err.OperatorErrorCode(); got != r.code {
				t.Fatalf("code = %s, want %s", got, r.code)
			}
			if r.err.IsUnauthorized() != r.unauthorized || r.err.IsUnreachable() != r.unreachable || r.err.IsRedfish() != r.redfish {
				t.Fatalf("predicates = %v %v %v", r.err.IsUnauthorized(), r.err.IsUnreachable(), r.err.IsRedfish())
			}
			n, ok := r.err.IntermittentUnauthorizedCount()
			if ok != (r.count != nil) || (ok && n != *r.count) {
				t.Fatalf("intermittent count = %d %v", n, ok)
			}
			text, has := r.err.OperatorMitigation()
			if has != (r.group != "") {
				t.Fatalf("mitigation present = %v (%q), group %q", has, text, r.group)
			}
			if has {
				if prev, seen := groupText[r.group]; seen && prev != text {
					t.Fatalf("group %s has two texts", r.group)
				}
				groupText[r.group] = text
			}
		})
	}
	seen := map[string]string{}
	for g, text := range groupText {
		if other, dup := seen[text]; dup {
			t.Fatalf("groups %s and %s share one mitigation", g, other)
		}
		seen[text] = g
	}
	if groupText["dpu"] != InvalidDpuRedfishBiosResponseMitigation {
		t.Fatalf("dpu mitigation = %q", groupText["dpu"])
	}

	var asError error = ErrOther("x")
	var target *EndpointExplorationError
	if !errors.As(asError, &target) {
		t.Fatal("must be usable as error")
	}
}

func TestEndpointExplorationErrorDecoding(t *testing.T) {
	decode := func(in string) (*EndpointExplorationError, error) {
		var e EndpointExplorationError
		err := json.Unmarshal([]byte(in), &e)
		return &e, err
	}
	accept := []struct {
		name string
		in   string
		want *EndpointExplorationError
	}{
		// Rust test `missing_vendor_decodes_legacy_unit_variant`.
		{"legacy MissingVendor", `{"Type":"MissingVendor"}`, ErrMissingVendor(nil)},
		{"MissingVendor observed", `{"Type":"MissingVendor","observed":"SomeNewVendor"}`, ErrMissingVendor(sp("SomeNewVendor"))},
		// The JSON written by migration fixtures.
		{"lowercase credential keys", `{"Type": "MissingCredentials", "key": "blank", "cause": "blank"}`, ErrMissingCredentials("blank", "blank")},
		// `#[serde(default)]` fields.
		{"MissingCredentials default key", `{"Type":"MissingCredentials","cause":"c"}`, ErrMissingCredentials("", "c")},
		{"SecretsEngineError default cause", `{"Type":"SecretsEngineError"}`, ErrSecretsEngine("")},
		{"ConnectionTimeout default count", `{"Type":"ConnectionTimeout","Details":"d"}`, ErrConnectionTimeout("d", 0)},
		{"IntermittentUnauthorized default count", `{"Type":"IntermittentUnauthorized","Details":"d"}`, ErrIntermittentUnauthorized("d", nil, nil, 0)},
		// A missing Option field reads as None.
		{"Unreachable without details", `{"Type":"Unreachable"}`, ErrUnreachable(nil)},
		{"MissingRedfish without uri", `{"Type":"MissingRedfish"}`, ErrMissingRedfish(nil)},
		{"MissingRedfish uri", `{"Type":"MissingRedfish","uri":"/redfish/v1"}`, ErrMissingRedfish(sp("/redfish/v1"))},
		{"unknown keys ignored", `{"Type":"Other","Details":"d","Extra":1}`, ErrOther("d")},
		{"tag need not be first", `{"Details":"d","Type":"Other"}`, ErrOther("d")},
	}
	for _, c := range accept {
		t.Run(c.name, func(t *testing.T) {
			got, err := decode(c.in)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %#v (%v), want %#v", got, err, c.want)
			}
		})
	}
	reject := map[string]string{
		"unknown variant":             `{"Type":"SomethingNew"}`,
		"no tag":                      `{"Details":"d"}`,
		"missing required string":     `{"Type":"Other"}`,
		"wrong case for PascalCase":   `{"Type":"Other","details":"d"}`,
		"wrong case for snake_case":   `{"Type":"UnsupportedVendor","Vendor":"v"}`,
		"SetCredentials without key":  `{"Type":"SetCredentials","cause":"c"}`,
		"MissingCredentials no cause": `{"Type":"MissingCredentials","key":"k"}`,
		"null for a String":           `{"Type":"Other","Details":null}`,
		"response code out of u16":    `{"Type":"RedfishError","Details":"d","ResponseCode":70000}`,
	}
	for name, in := range reject {
		t.Run(name, func(t *testing.T) {
			if got, err := decode(in); err == nil {
				t.Fatalf("decoded %s as %#v", in, got)
			}
		})
	}
}

// Rust `{:?}` escaping used by the Display strings.
func TestErrorDisplayEscapesDetails(t *testing.T) {
	got := ErrConnectionRefused("a \"quoted\"\nline\\").Error()
	want := `the connection to the endpoint was refused: "a \"quoted\"\nline\\"`
	if got != want {
		t.Fatalf("got %s", got)
	}
	if got := ErrUnreachable(nil).Error(); got != "the endpoint was not reachable due to a generic network issue: None" {
		t.Fatalf("got %s", got)
	}
	if got := ErrMissingVendor(sp("")).Error(); got[:95] != `BMC ServiceRoot (/redfish/v1) did not report a recognized vendor (observed vendor/oem = Some(""))`[:95] {
		t.Fatalf("got %s", got)
	}
	if got := ErrRedfish("d", sp("b"), nil).Error(); got != `error while performing redfish request: d: Some("b") (response code: None)` {
		t.Fatalf("got %s", got)
	}
}
