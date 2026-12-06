package explorermodel

import (
	"encoding/json"
	"fmt"
)

// ExplorationErrorType is the variant name of an EndpointExplorationError,
// which is the value of its JSON `Type` tag.
type ExplorationErrorType string

const (
	ErrTypeConnectionTimeout               ExplorationErrorType = "ConnectionTimeout"
	ErrTypeConnectionRefused               ExplorationErrorType = "ConnectionRefused"
	ErrTypeUnreachable                     ExplorationErrorType = "Unreachable"
	ErrTypeUnsupportedVendor               ExplorationErrorType = "UnsupportedVendor"
	ErrTypeRedfishError                    ExplorationErrorType = "RedfishError"
	ErrTypeUnauthorized                    ExplorationErrorType = "Unauthorized"
	ErrTypeMissingCredentials              ExplorationErrorType = "MissingCredentials"
	ErrTypeSecretsEngineError              ExplorationErrorType = "SecretsEngineError"
	ErrTypeSetCredentials                  ExplorationErrorType = "SetCredentials"
	ErrTypeMissingRedfish                  ExplorationErrorType = "MissingRedfish"
	ErrTypeMissingVendor                   ExplorationErrorType = "MissingVendor"
	ErrTypeAvoidLockout                    ExplorationErrorType = "AvoidLockout"
	ErrTypeOther                           ExplorationErrorType = "Other"
	ErrTypeVikingFWInventoryForbiddenError ExplorationErrorType = "VikingFWInventoryForbiddenError"
	ErrTypeInvalidDpuRedfishBiosResponse   ExplorationErrorType = "InvalidDpuRedfishBiosResponse"
	ErrTypeIntermittentUnauthorized        ExplorationErrorType = "IntermittentUnauthorized"
)

// EndpointExplorationError describes an error met while exploring an
// endpoint. It is Rust's enum of the same name flattened into one struct:
// Type selects the variant and only that variant's fields are meaningful.
// Build values with the constructor functions below.
//
//	ConnectionTimeout                Details, ConsecutiveCount
//	ConnectionRefused                Details
//	Unreachable                      OptDetails
//	UnsupportedVendor                Vendor
//	RedfishError                     Details, ResponseBody, ResponseCode
//	Unauthorized                     Details, ResponseBody, ResponseCode
//	MissingCredentials               Key, Cause
//	SecretsEngineError               Cause
//	SetCredentials                   Key, Cause
//	MissingRedfish                   URI
//	MissingVendor                    Observed
//	AvoidLockout                     (none)
//	Other                            Details
//	VikingFWInventoryForbiddenError  Details, ResponseBody, ResponseCode
//	InvalidDpuRedfishBiosResponse    Details, ResponseBody, ResponseCode
//	IntermittentUnauthorized         Details, ResponseBody, ResponseCode, ConsecutiveCount
type EndpointExplorationError struct {
	Type ExplorationErrorType

	Details string
	// OptDetails is the `details: Option<String>` of Unreachable.
	OptDetails       *string
	ResponseBody     *string
	ResponseCode     *uint16
	ConsecutiveCount uint32
	Vendor           string
	Key              string
	Cause            string
	URI              *string
	Observed         *string
}

func ErrConnectionTimeout(details string, consecutiveCount uint32) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeConnectionTimeout, Details: details, ConsecutiveCount: consecutiveCount}
}

func ErrConnectionRefused(details string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeConnectionRefused, Details: details}
}

func ErrUnreachable(details *string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeUnreachable, OptDetails: details}
}

func ErrUnsupportedVendor(vendor string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeUnsupportedVendor, Vendor: vendor}
}

func ErrRedfish(details string, responseBody *string, responseCode *uint16) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeRedfishError, Details: details, ResponseBody: responseBody, ResponseCode: responseCode}
}

func ErrUnauthorized(details string, responseBody *string, responseCode *uint16) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeUnauthorized, Details: details, ResponseBody: responseBody, ResponseCode: responseCode}
}

func ErrMissingCredentials(key, cause string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeMissingCredentials, Key: key, Cause: cause}
}

func ErrSecretsEngine(cause string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeSecretsEngineError, Cause: cause}
}

func ErrSetCredentials(key, cause string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeSetCredentials, Key: key, Cause: cause}
}

func ErrMissingRedfish(uri *string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeMissingRedfish, URI: uri}
}

func ErrMissingVendor(observed *string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeMissingVendor, Observed: observed}
}

func ErrAvoidLockout() *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeAvoidLockout}
}

func ErrOther(details string) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeOther, Details: details}
}

func ErrVikingFWInventoryForbidden(details string, responseBody *string, responseCode *uint16) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeVikingFWInventoryForbiddenError, Details: details, ResponseBody: responseBody, ResponseCode: responseCode}
}

func ErrInvalidDpuRedfishBiosResponse(details string, responseBody *string, responseCode *uint16) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeInvalidDpuRedfishBiosResponse, Details: details, ResponseBody: responseBody, ResponseCode: responseCode}
}

func ErrIntermittentUnauthorized(details string, responseBody *string, responseCode *uint16, consecutiveCount uint32) *EndpointExplorationError {
	return &EndpointExplorationError{Type: ErrTypeIntermittentUnauthorized, Details: details, ResponseBody: responseBody, ResponseCode: responseCode, ConsecutiveCount: consecutiveCount}
}

func rustDebugOptU16(v *uint16) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", *v)
}

// Error is Rust's Display (the thiserror messages).
func (e *EndpointExplorationError) Error() string {
	switch e.Type {
	case ErrTypeConnectionTimeout:
		return "site-explorer timed out communicating with the endpoint: " + rustDebugStr(e.Details)
	case ErrTypeConnectionRefused:
		return "the connection to the endpoint was refused: " + rustDebugStr(e.Details)
	case ErrTypeUnreachable:
		return "the endpoint was not reachable due to a generic network issue: " + rustDebugOptStr(e.OptDetails)
	case ErrTypeUnsupportedVendor:
		return fmt.Sprintf("redfish vendor '%s' not supported", e.Vendor)
	case ErrTypeRedfishError:
		return fmt.Sprintf("error while performing redfish request: %s: %s (response code: %s)",
			e.Details, rustDebugOptStr(e.ResponseBody), rustDebugOptU16(e.ResponseCode))
	case ErrTypeUnauthorized:
		return "unauthorized: " + e.Details
	case ErrTypeMissingCredentials:
		return "missing credential " + e.Key
	case ErrTypeSecretsEngineError:
		return "secrets engine error occurred: " + e.Cause
	case ErrTypeSetCredentials:
		return fmt.Sprintf("failed setting credential %s: %s", e.Key, e.Cause)
	case ErrTypeMissingRedfish:
		return "endpoint is not a BMC with redfish support at the specified URI"
	case ErrTypeMissingVendor:
		return "BMC ServiceRoot (/redfish/v1) did not report a recognized vendor (observed vendor/oem = " +
			rustDebugOptStr(e.Observed) +
			"); an empty value usually means the BMC is still initializing and exploration will retry"
	case ErrTypeAvoidLockout:
		return "site explorer will not explore this endpoint to avoid lockout: it could not login previously"
	case ErrTypeOther:
		return "error: " + e.Details
	case ErrTypeVikingFWInventoryForbiddenError:
		return "DGX H100 firmware inventory request was forbidden: " + e.Details
	case ErrTypeInvalidDpuRedfishBiosResponse:
		return "invalid redfish response for DPU BIOS: " + e.Details
	case ErrTypeIntermittentUnauthorized:
		return fmt.Sprintf("intermittent unauthorized error (attempt %d): %s", e.ConsecutiveCount, e.Details)
	}
	return fmt.Sprintf("unknown exploration error type %q", string(e.Type))
}

// IsUnauthorized is true for Unauthorized and AvoidLockout.
func (e *EndpointExplorationError) IsUnauthorized() bool {
	return e.Type == ErrTypeUnauthorized || e.Type == ErrTypeAvoidLockout
}

// IsUnreachable is true for ConnectionTimeout, ConnectionRefused and
// Unreachable.
func (e *EndpointExplorationError) IsUnreachable() bool {
	return e.Type == ErrTypeConnectionTimeout || e.Type == ErrTypeConnectionRefused || e.Type == ErrTypeUnreachable
}

// IsRedfish is true for RedfishError and InvalidDpuRedfishBiosResponse.
func (e *EndpointExplorationError) IsRedfish() bool {
	return e.Type == ErrTypeRedfishError || e.Type == ErrTypeInvalidDpuRedfishBiosResponse
}

// IntermittentUnauthorizedCount returns the consecutive count of an
// IntermittentUnauthorized error.
func (e *EndpointExplorationError) IntermittentUnauthorizedCount() (uint32, bool) {
	if e.Type == ErrTypeIntermittentUnauthorized {
		return e.ConsecutiveCount, true
	}
	return 0, false
}

// InvalidDpuRedfishBiosResponseMitigation is the operator mitigation of the
// DPU BIOS variant.
const InvalidDpuRedfishBiosResponseMitigation = "During DPU initialization, the machine controller retries BIOS setup and may restart " +
	"the DPU to recover missing BIOS attributes. If the error persists, check DPU firmware " +
	"and BMC health."

// OperatorErrorCode is the stable `SYSTEM-SUBSYSTEM-CODE` operator code.
func (e *EndpointExplorationError) OperatorErrorCode() string {
	code := func(n int) string { return fmt.Sprintf("NICO-SITEEXPLORER-%d", n) }
	switch e.Type {
	case ErrTypeConnectionTimeout:
		return code(100)
	case ErrTypeConnectionRefused:
		return code(101)
	case ErrTypeUnreachable:
		return code(102)
	case ErrTypeUnsupportedVendor:
		return code(120)
	case ErrTypeMissingRedfish:
		return code(121)
	case ErrTypeMissingVendor:
		return code(122)
	case ErrTypeRedfishError:
		return code(130)
	case ErrTypeVikingFWInventoryForbiddenError:
		return code(131)
	case ErrTypeUnauthorized:
		return code(140)
	case ErrTypeMissingCredentials:
		return code(141)
	case ErrTypeSecretsEngineError:
		return code(142)
	case ErrTypeSetCredentials:
		return code(143)
	case ErrTypeAvoidLockout:
		return code(144)
	case ErrTypeIntermittentUnauthorized:
		return code(145)
	case ErrTypeInvalidDpuRedfishBiosResponse:
		return "NICO-DPU-134"
	default:
		return code(199)
	}
}

// OperatorMitigation is the operator action for this error, when one is known.
func (e *EndpointExplorationError) OperatorMitigation() (string, bool) {
	switch e.Type {
	case ErrTypeConnectionTimeout, ErrTypeConnectionRefused, ErrTypeUnreachable:
		return "Verify endpoint network reachability and that the BMC Redfish service is listening.", true
	case ErrTypeUnsupportedVendor, ErrTypeMissingVendor:
		return "Confirm the endpoint's BMC vendor and model are listed in the NICo Hardware " +
			"Compatibility List " +
			"(https://docs.nvidia.com/infra-controller/documentation/reference/hardware-compatibility-list); " +
			"an unsupported or unidentified BMC cannot be explored.", true
	case ErrTypeUnauthorized, ErrTypeMissingCredentials, ErrTypeSecretsEngineError, ErrTypeSetCredentials, ErrTypeAvoidLockout:
		return "Set or correct this endpoint's BMC credentials with " +
			"`PUT /v2/org/{org}/nico/credential/bmc` or " +
			"`nicocli bmc-credential create`, then re-explore it with " +
			"`nico-admin-cli site-explorer refresh <bmc-ip>`.", true
	case ErrTypeIntermittentUnauthorized:
		return "Transient: site explorer retries automatically on its next run (~2 min), or " +
			"force one now with `nico-admin-cli site-explorer refresh <bmc-ip>`. If " +
			"unauthorized responses persist across runs, correct the BMC credentials with " +
			"`PUT /v2/org/{org}/nico/credential/bmc` or " +
			"`nicocli bmc-credential create`.", true
	case ErrTypeInvalidDpuRedfishBiosResponse:
		return InvalidDpuRedfishBiosResponseMitigation, true
	case ErrTypeVikingFWInventoryForbiddenError:
		return "No immediate action needed: site explorer treats this DGX H100 " +
			"firmware-inventory response as transient and retries on its next run (~2 min). " +
			"Force one now with `nico-admin-cli site-explorer refresh <bmc-ip>` if needed. " +
			"For general DGX H100/H200 Redfish API information, see " +
			"https://docs.nvidia.com/dgx/dgxh100-user-guide/redfish-api-supp.html.", true
	}
	return "", false
}

// MarshalJSON writes the internally tagged form: `Type` first, then the
// variant's fields in Rust declaration order.
func (e EndpointExplorationError) MarshalJSON() ([]byte, error) {
	var w objectWriter
	w.field("Type", string(e.Type))
	switch e.Type {
	case ErrTypeConnectionTimeout:
		w.field("Details", e.Details)
		w.field("ConsecutiveCount", e.ConsecutiveCount)
	case ErrTypeConnectionRefused, ErrTypeOther:
		w.field("Details", e.Details)
	case ErrTypeUnreachable:
		w.field("Details", e.OptDetails)
	case ErrTypeUnsupportedVendor:
		w.field("vendor", e.Vendor)
	case ErrTypeRedfishError, ErrTypeUnauthorized, ErrTypeVikingFWInventoryForbiddenError, ErrTypeInvalidDpuRedfishBiosResponse:
		w.field("Details", e.Details)
		w.field("ResponseBody", e.ResponseBody)
		w.field("ResponseCode", e.ResponseCode)
	case ErrTypeMissingCredentials, ErrTypeSetCredentials:
		w.field("key", e.Key)
		w.field("cause", e.Cause)
	case ErrTypeSecretsEngineError:
		w.field("cause", e.Cause)
	case ErrTypeMissingRedfish:
		w.field("uri", e.URI)
	case ErrTypeMissingVendor:
		w.field("observed", e.Observed)
	case ErrTypeAvoidLockout:
	case ErrTypeIntermittentUnauthorized:
		w.field("Details", e.Details)
		w.field("ResponseBody", e.ResponseBody)
		w.field("ResponseCode", e.ResponseCode)
		w.field("ConsecutiveCount", e.ConsecutiveCount)
	default:
		return nil, fmt.Errorf("EndpointExplorationError: unknown variant %q", string(e.Type))
	}
	return w.bytes()
}

// UnmarshalJSON reads the internally tagged form with serde's rules: fields
// that are not `Option` and have no `#[serde(default)]` are required.
func (e *EndpointExplorationError) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return fmt.Errorf("EndpointExplorationError: %w", err)
	}
	if keys == nil {
		return fmt.Errorf("EndpointExplorationError: invalid type: null, expected internally tagged enum")
	}
	rawType, ok := keys["Type"]
	if !ok {
		return fmt.Errorf("EndpointExplorationError: missing field `Type`")
	}
	var typ string
	if err := json.Unmarshal(rawType, &typ); err != nil || isNull(rawType) {
		return fmt.Errorf("EndpointExplorationError: invalid `Type` tag")
	}
	out := EndpointExplorationError{Type: ExplorationErrorType(typ)}

	// field decodes one key into dst. A required field must be present and
	// not null; an optional one keeps dst's zero value when missing or null
	// (`Option`), or when missing (`#[serde(default)]`).
	field := func(key string, dst any, required bool) error {
		raw, ok := keys[key]
		if !ok || isNull(raw) {
			if required || (ok && !isOptional(dst)) {
				if !ok {
					return fmt.Errorf("EndpointExplorationError::%s: missing field `%s`", typ, key)
				}
				return fmt.Errorf("EndpointExplorationError::%s: field `%s` must not be null", typ, key)
			}
			return nil
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return fmt.Errorf("EndpointExplorationError::%s: field `%s`: %w", typ, key, err)
		}
		return nil
	}
	response := func() error {
		if err := field("Details", &out.Details, true); err != nil {
			return err
		}
		if err := field("ResponseBody", &out.ResponseBody, false); err != nil {
			return err
		}
		return field("ResponseCode", &out.ResponseCode, false)
	}

	var err error
	switch out.Type {
	case ErrTypeConnectionTimeout:
		if err = field("Details", &out.Details, true); err == nil {
			err = field("ConsecutiveCount", &out.ConsecutiveCount, false)
		}
	case ErrTypeConnectionRefused, ErrTypeOther:
		err = field("Details", &out.Details, true)
	case ErrTypeUnreachable:
		err = field("Details", &out.OptDetails, false)
	case ErrTypeUnsupportedVendor:
		err = field("vendor", &out.Vendor, true)
	case ErrTypeRedfishError, ErrTypeUnauthorized, ErrTypeVikingFWInventoryForbiddenError, ErrTypeInvalidDpuRedfishBiosResponse:
		err = response()
	case ErrTypeMissingCredentials:
		if err = field("key", &out.Key, false); err == nil {
			err = field("cause", &out.Cause, true)
		}
	case ErrTypeSecretsEngineError:
		err = field("cause", &out.Cause, false)
	case ErrTypeSetCredentials:
		if err = field("key", &out.Key, true); err == nil {
			err = field("cause", &out.Cause, true)
		}
	case ErrTypeMissingRedfish:
		err = field("uri", &out.URI, false)
	case ErrTypeMissingVendor:
		err = field("observed", &out.Observed, false)
	case ErrTypeAvoidLockout:
	case ErrTypeIntermittentUnauthorized:
		if err = response(); err == nil {
			err = field("ConsecutiveCount", &out.ConsecutiveCount, false)
		}
	default:
		return fmt.Errorf("EndpointExplorationError: unknown variant `%s`", typ)
	}
	if err != nil {
		return err
	}
	*e = out
	return nil
}

// isOptional reports whether dst is a pointer to a pointer, the Go form of a
// Rust `Option` field.
func isOptional(dst any) bool {
	switch dst.(type) {
	case **string, **uint16:
		return true
	}
	return false
}
