package statecontroller

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// The values of the "outcome" tag of a persisted outcome.
const (
	OutcomeWait                 = "wait"
	OutcomeError                = "error"
	OutcomeTransition           = "transition"
	OutcomeDoNothing            = "donothing"
	OutcomeDoNothingWithDetails = "donothingwithdetails" // legacy, read only
)

// PersistentSourceReference is where in the code an outcome was produced.
type PersistentSourceReference struct {
	File string `json:"file"`
	Line uint32 `json:"line"`
}

func (r PersistentSourceReference) String() string {
	return fmt.Sprintf("PersistentSourceReference { file: %s, line: %d }", strconv.Quote(r.File), r.Line)
}

// PersistentStateHandlerOutcome is the result of a state handler iteration
// as it is stored in the object's controller_state_outcome jsonb column
// (Core: model::controller_outcome::PersistentStateHandlerOutcome). Its JSON
// is what Core's serde writes:
//
//	{"outcome":"wait","reason":"...","source_ref":{"file":"...","line":1}}
//	{"outcome":"error","err":"...","source_ref":{...}}
//	{"outcome":"transition","source_ref":{...}}
//	{"outcome":"donothing","source_ref":{...}}
//	{"outcome":"donothingwithdetails"}
//
// source_ref is left out when it is nil.
type PersistentStateHandlerOutcome struct {
	// Outcome is one of the Outcome* constants.
	Outcome string
	// Reason is set for OutcomeWait.
	Reason string
	// Err is set for OutcomeError.
	Err string
	// SourceRef is nil for OutcomeDoNothingWithDetails.
	SourceRef *PersistentSourceReference
}

// jsonString encodes s without Go's HTML escaping, which serde does not do.
func jsonString(s string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// JSON returns the text serde_json writes for the outcome, byte for byte:
// the tag, the variant's own field, then source_ref. This is what Value
// binds. (json.Marshal yields the same document, except that encoding/json
// rewrites <, > and & inside strings as \u003c, \u003e and \u0026.)
func (o PersistentStateHandlerOutcome) JSON() (string, error) {
	b, err := o.MarshalJSON()
	return string(b), err
}

// MarshalJSON writes the fields in serde's order: the tag, the variant's
// own field, then source_ref.
func (o PersistentStateHandlerOutcome) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"outcome":`)
	buf.Write(jsonString(o.Outcome))
	switch o.Outcome {
	case OutcomeWait:
		buf.WriteString(`,"reason":`)
		buf.Write(jsonString(o.Reason))
	case OutcomeError:
		buf.WriteString(`,"err":`)
		buf.Write(jsonString(o.Err))
	case OutcomeTransition, OutcomeDoNothing:
	case OutcomeDoNothingWithDetails:
		buf.WriteString("}")
		return buf.Bytes(), nil
	default:
		return nil, fmt.Errorf("unknown outcome %q", o.Outcome)
	}
	if o.SourceRef != nil {
		buf.WriteString(`,"source_ref":{"file":`)
		buf.Write(jsonString(o.SourceRef.File))
		buf.WriteString(`,"line":`)
		buf.WriteString(strconv.FormatUint(uint64(o.SourceRef.Line), 10))
		buf.WriteString("}")
	}
	buf.WriteString("}")
	return buf.Bytes(), nil
}

// UnmarshalJSON accepts what serde accepts: the tag is required and must be
// a known lowercase variant, "reason" is required for wait and "err" for
// error, source_ref may be absent or null, and other fields are ignored.
func (o *PersistentStateHandlerOutcome) UnmarshalJSON(b []byte) error {
	var raw struct {
		Outcome   *string                    `json:"outcome"`
		Reason    *string                    `json:"reason"`
		Err       *string                    `json:"err"`
		SourceRef *PersistentSourceReference `json:"source_ref"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if raw.Outcome == nil {
		return errors.New("missing field `outcome`")
	}
	out := PersistentStateHandlerOutcome{Outcome: *raw.Outcome, SourceRef: raw.SourceRef}
	switch *raw.Outcome {
	case OutcomeWait:
		if raw.Reason == nil {
			return errors.New("missing field `reason`")
		}
		out.Reason = *raw.Reason
	case OutcomeError:
		if raw.Err == nil {
			return errors.New("missing field `err`")
		}
		out.Err = *raw.Err
	case OutcomeTransition, OutcomeDoNothing:
	case OutcomeDoNothingWithDetails:
		out.SourceRef = nil
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `wait`, `error`, `transition`, `donothing`, `donothingwithdetails`", *raw.Outcome)
	}
	*o = out
	return nil
}

// Value binds the outcome as its JSON text, for a jsonb parameter.
func (o PersistentStateHandlerOutcome) Value() (driver.Value, error) {
	s, err := o.JSON()
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Scan reads the outcome from a json or jsonb column.
func (o *PersistentStateHandlerOutcome) Scan(src any) error {
	switch t := src.(type) {
	case string:
		return o.UnmarshalJSON([]byte(t))
	case []byte:
		return o.UnmarshalJSON(t)
	default:
		return fmt.Errorf("statecontroller: cannot scan %T into an outcome", src)
	}
}

// String is the form Core's Display prints (Rust's Debug form).
func (o PersistentStateHandlerOutcome) String() string {
	ref := "None"
	if o.SourceRef != nil {
		ref = "Some(" + o.SourceRef.String() + ")"
	}
	switch o.Outcome {
	case OutcomeWait:
		return fmt.Sprintf("Wait { reason: %s, source_ref: %s }", strconv.Quote(o.Reason), ref)
	case OutcomeError:
		return fmt.Sprintf("Error { err: %s, source_ref: %s }", strconv.Quote(o.Err), ref)
	case OutcomeTransition:
		return fmt.Sprintf("Transition { source_ref: %s }", ref)
	case OutcomeDoNothing:
		return fmt.Sprintf("DoNothing { source_ref: %s }", ref)
	default:
		return "DoNothingWithDetails"
	}
}
