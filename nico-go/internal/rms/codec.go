package rms

import (
	"fmt"
	"reflect"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The Go structs of messages.go carry a `pb:"<proto field name>"` tag on
// every field that maps to a proto field. The mapping between a Go field and
// a proto field is fixed by the proto field's shape:
//
//	map<string, V>            map[string]V
//	repeated T                []T
//	message                   *Struct
//	optional / oneof scalar   *T   (explicit presence: nil is "not set")
//	scalar, enum              T    (proto3 implicit presence: the zero value is not sent)
//
// with T one of string, bool, int32, int64, uint32, uint64, float64 and
// []byte, and enums as int32 (prost's representation). checkStruct verifies
// a struct type against a message descriptor; encode and decode return its
// error rather than building a wrong message.

const tagName = "pb"

// checkStruct verifies that every tagged field of t exists in md with a
// compatible shape.
func checkStruct(md protoreflect.MessageDescriptor, t reflect.Type) error {
	return checkStructSeen(md, t, map[reflect.Type]bool{})
}

func checkStructSeen(md protoreflect.MessageDescriptor, t reflect.Type, seen map[reflect.Type]bool) error {
	if t.Kind() != reflect.Struct {
		return fmt.Errorf("rms: %s for message %s is not a struct", t, md.FullName())
	}
	if seen[t] {
		return nil
	}
	seen[t] = true
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		name, ok := sf.Tag.Lookup(tagName)
		if !ok {
			continue
		}
		fd := md.Fields().ByName(protoreflect.Name(name))
		if fd == nil {
			return fmt.Errorf("rms: %s.%s: message %s has no field %q", t, sf.Name, md.FullName(), name)
		}
		if err := checkField(fd, sf.Type, seen); err != nil {
			return fmt.Errorf("rms: %s.%s (%s.%s): %w", t, sf.Name, md.FullName(), name, err)
		}
	}
	return nil
}

func checkField(fd protoreflect.FieldDescriptor, t reflect.Type, seen map[reflect.Type]bool) error {
	switch {
	case fd.IsMap():
		if t.Kind() != reflect.Map || t.Key().Kind() != reflect.String || fd.MapKey().Kind() != protoreflect.StringKind {
			return fmt.Errorf("map field needs map[string]V, got %s", t)
		}
		return checkElement(fd.MapValue(), t.Elem(), seen)
	case fd.IsList():
		if t.Kind() != reflect.Slice || (fd.Kind() != protoreflect.BytesKind && t.Elem().Kind() == reflect.Uint8) {
			return fmt.Errorf("repeated field needs a slice, got %s", t)
		}
		return checkElement(fd, t.Elem(), seen)
	case fd.Kind() == protoreflect.MessageKind:
		if t.Kind() != reflect.Pointer {
			return fmt.Errorf("message field needs a pointer to a struct, got %s", t)
		}
		return checkStructSeen(fd.Message(), t.Elem(), seen)
	case fd.HasPresence():
		if t.Kind() != reflect.Pointer {
			return fmt.Errorf("field with explicit presence needs a pointer, got %s", t)
		}
		return checkScalar(fd, t.Elem())
	}
	return checkScalar(fd, t)
}

// checkElement checks the element type of a list or the value type of a map.
func checkElement(fd protoreflect.FieldDescriptor, t reflect.Type, seen map[reflect.Type]bool) error {
	if fd.Kind() == protoreflect.MessageKind {
		if t.Kind() != reflect.Struct {
			return fmt.Errorf("message element needs a struct, got %s", t)
		}
		return checkStructSeen(fd.Message(), t, seen)
	}
	return checkScalar(fd, t)
}

func checkScalar(fd protoreflect.FieldDescriptor, t reflect.Type) error {
	var want reflect.Kind
	switch fd.Kind() {
	case protoreflect.StringKind:
		want = reflect.String
	case protoreflect.BoolKind:
		want = reflect.Bool
	case protoreflect.EnumKind, protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		want = reflect.Int32
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		want = reflect.Int64
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		want = reflect.Uint32
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		want = reflect.Uint64
	case protoreflect.DoubleKind:
		want = reflect.Float64
	case protoreflect.BytesKind:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return nil
		}
		return fmt.Errorf("bytes field needs []byte, got %s", t)
	default:
		return fmt.Errorf("proto kind %s is not supported", fd.Kind())
	}
	if t.Kind() != want {
		return fmt.Errorf("proto kind %s needs Go kind %s, got %s", fd.Kind(), want, t)
	}
	return nil
}

// encode builds the dynamic message of md from the struct v.
func encode(md protoreflect.MessageDescriptor, v reflect.Value) (*dynamicpb.Message, error) {
	if err := checkStruct(md, v.Type()); err != nil {
		return nil, err
	}
	return encodeChecked(md, v), nil
}

func encodeChecked(md protoreflect.MessageDescriptor, v reflect.Value) *dynamicpb.Message {
	m := dynamicpb.NewMessage(md)
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name, ok := t.Field(i).Tag.Lookup(tagName)
		if !ok {
			continue
		}
		fd := md.Fields().ByName(protoreflect.Name(name))
		fv := v.Field(i)
		switch {
		case fd.IsMap():
			if fv.Len() == 0 {
				continue
			}
			entries := m.Mutable(fd).Map()
			iter := fv.MapRange()
			for iter.Next() {
				entries.Set(protoreflect.ValueOfString(iter.Key().String()).MapKey(), encodeValue(fd.MapValue(), iter.Value()))
			}
		case fd.IsList():
			if fv.Len() == 0 {
				continue
			}
			list := m.Mutable(fd).List()
			for j := 0; j < fv.Len(); j++ {
				list.Append(encodeValue(fd, fv.Index(j)))
			}
		case fv.Kind() == reflect.Pointer:
			if fv.IsNil() {
				continue
			}
			m.Set(fd, encodeValue(fd, fv.Elem()))
		default:
			if fv.IsZero() {
				continue
			}
			m.Set(fd, encodeValue(fd, fv))
		}
	}
	return m
}

// encodeValue converts one element (a struct for a message, a scalar
// otherwise).
func encodeValue(fd protoreflect.FieldDescriptor, v reflect.Value) protoreflect.Value {
	switch fd.Kind() {
	case protoreflect.MessageKind:
		return protoreflect.ValueOfMessage(encodeChecked(fd.Message(), v))
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(v.String())
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(v.Bool())
	case protoreflect.EnumKind:
		return protoreflect.ValueOfEnum(protoreflect.EnumNumber(v.Int()))
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return protoreflect.ValueOfInt32(int32(v.Int()))
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return protoreflect.ValueOfInt64(v.Int())
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return protoreflect.ValueOfUint32(uint32(v.Uint()))
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return protoreflect.ValueOfUint64(v.Uint())
	case protoreflect.DoubleKind:
		return protoreflect.ValueOfFloat64(v.Float())
	default: // BytesKind (checkScalar admits nothing else)
		return protoreflect.ValueOfBytes(v.Bytes())
	}
}

// decode fills the struct v (settable) from m.
func decode(m protoreflect.Message, v reflect.Value) error {
	if err := checkStruct(m.Descriptor(), v.Type()); err != nil {
		return err
	}
	decodeChecked(m, v)
	return nil
}

func decodeChecked(m protoreflect.Message, v reflect.Value) {
	md := m.Descriptor()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name, ok := t.Field(i).Tag.Lookup(tagName)
		if !ok {
			continue
		}
		fd := md.Fields().ByName(protoreflect.Name(name))
		fv := v.Field(i)
		switch {
		case fd.IsMap():
			entries := m.Get(fd).Map()
			if entries.Len() == 0 {
				fv.SetZero()
				continue
			}
			out := reflect.MakeMapWithSize(fv.Type(), entries.Len())
			entries.Range(func(k protoreflect.MapKey, value protoreflect.Value) bool {
				elem := reflect.New(fv.Type().Elem()).Elem()
				decodeValue(fd.MapValue(), value, elem)
				out.SetMapIndex(reflect.ValueOf(k.String()), elem)
				return true
			})
			fv.Set(out)
		case fd.IsList():
			list := m.Get(fd).List()
			if list.Len() == 0 {
				fv.SetZero()
				continue
			}
			out := reflect.MakeSlice(fv.Type(), list.Len(), list.Len())
			for j := 0; j < list.Len(); j++ {
				decodeValue(fd, list.Get(j), out.Index(j))
			}
			fv.Set(out)
		case fv.Kind() == reflect.Pointer:
			if !m.Has(fd) {
				fv.SetZero()
				continue
			}
			elem := reflect.New(fv.Type().Elem())
			decodeValue(fd, m.Get(fd), elem.Elem())
			fv.Set(elem)
		default:
			decodeValue(fd, m.Get(fd), fv)
		}
	}
}

func decodeValue(fd protoreflect.FieldDescriptor, value protoreflect.Value, out reflect.Value) {
	switch fd.Kind() {
	case protoreflect.MessageKind:
		decodeChecked(value.Message(), out)
	case protoreflect.StringKind:
		out.SetString(value.String())
	case protoreflect.BoolKind:
		out.SetBool(value.Bool())
	case protoreflect.EnumKind:
		out.SetInt(int64(value.Enum()))
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		out.SetInt(value.Int())
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		out.SetUint(value.Uint())
	case protoreflect.DoubleKind:
		out.SetFloat(value.Float())
	default: // BytesKind
		out.SetBytes(append([]byte(nil), value.Bytes()...))
	}
}

// enumName is prost's `as_str_name` of an enum value: the proto value name,
// false when the number is not a value of the enum.
func enumName(enum string, number int32) (string, bool) {
	registry, err := descriptors()
	if err != nil {
		return "", false
	}
	d, err := registry.FindDescriptorByName(protoreflect.FullName(enum))
	if err != nil {
		return "", false
	}
	ed, ok := d.(protoreflect.EnumDescriptor)
	if !ok {
		return "", false
	}
	value := ed.Values().ByNumber(protoreflect.EnumNumber(number))
	if value == nil {
		return "", false
	}
	return string(value.Name()), true
}
