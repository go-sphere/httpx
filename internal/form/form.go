// Package form decodes the string values of a request (query, form body, route
// parameters, headers) into Go values.
//
// A [Decoder] reads one struct tag. The target is a pointer to one of:
//
//   - A struct. Only exported fields carrying the tag are bound; a field
//     without it, or with "-" or an empty tag, is left alone. Embedded structs
//     are flattened.
//   - A map[string]string or map[string][]string, which receives every key.
//
// A field is a string, bool, integer, float, []byte or [time.Time] (RFC 3339),
// a type defined from one of the first four, a pointer to any of these, or a
// slice of them. A key is matched whole: there is no syntax for nested
// structs, indexes or maps, so "a.b" and "a[0]" are ordinary names.
package form

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Decoder decodes values into structs by one struct tag. It caches what it
// learns about each struct type and is safe for concurrent use.
type Decoder struct {
	tag     string
	key     func(string) string
	structs sync.Map // reflect.Type -> *structPlan
}

// NewDecoder returns a Decoder that reads the struct tag named tag. key, if not
// nil, maps a name in a tag to the key it is looked up under.
func NewDecoder(tag string, key func(string) string) *Decoder {
	return &Decoder{tag: tag, key: key}
}

// Decode stores values in the struct or map dst points to and stops at the
// first value that does not parse. It does not retain or modify values.
//
// A key that is absent leaves its field alone, as does an empty value for a
// number or a time; an empty bool is false. A field that is not a slice takes
// the first value of a repeated key. A slice appends to what it holds.
//
// A tagged field of an unsupported type is an error whether or not its key is
// present.
func (d *Decoder) Decode(dst any, values map[string][]string) error {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return errors.New("form: decode target must be a non-nil pointer")
	}
	for v.Elem().Kind() == reflect.Pointer {
		if v = v.Elem(); v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
	}
	if m, ok := convert[map[string]string](v); ok {
		if *m == nil {
			*m = make(map[string]string, len(values))
		}
		for k, vs := range values {
			if len(vs) > 0 {
				(*m)[k] = vs[0]
			}
		}
		return nil
	}
	if m, ok := convert[map[string][]string](v); ok {
		if *m == nil {
			*m = make(map[string][]string, len(values))
		}
		for k, vs := range values {
			(*m)[k] = slices.Clone(vs)
		}
		return nil
	}
	if v = v.Elem(); v.Kind() != reflect.Struct {
		return fmt.Errorf("form: cannot decode into %s", v.Type())
	}

	plan := d.plan(v.Type())
	if plan.err != nil {
		return plan.err
	}
	for i := range plan.fields {
		f := &plan.fields[i]
		vs := values[f.key]
		if len(vs) == 0 {
			continue
		}
		fv, err := fieldByIndex(v, f.index)
		if err == nil {
			err = f.set(fv, vs)
		}
		if err != nil {
			return fmt.Errorf("%s %q: %w", d.tag, f.key, err)
		}
	}
	return nil
}

// convert returns the pointer v as a *M if it points to an M or to a type
// defined from it, such as url.Values.
func convert[M any](v reflect.Value) (*M, bool) {
	t := reflect.TypeFor[*M]()
	if v.Elem().Kind() != reflect.Map || !v.CanConvert(t) {
		return nil, false
	}
	return v.Convert(t).Interface().(*M), true
}

// fieldByIndex is reflect.Value.FieldByIndex, allocating the nil embedded
// pointers on the way.
func fieldByIndex(v reflect.Value, index []int) (reflect.Value, error) {
	for i, x := range index {
		if i > 0 && v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, fmt.Errorf("cannot set embedded pointer to unexported %s", v.Type().Elem())
				}
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(x)
	}
	return v, nil
}

type structPlan struct {
	fields []field
	err    error
}

type field struct {
	key   string
	index []int
	set   setter
}

func (d *Decoder) plan(t reflect.Type) *structPlan {
	if p, ok := d.structs.Load(t); ok {
		return p.(*structPlan)
	}
	p := &structPlan{}
	p.err = d.collect(p, t, nil, nil)
	actual, _ := d.structs.LoadOrStore(t, p)
	return actual.(*structPlan)
}

// collect appends the tagged fields of t to p. index leads to t from the struct
// being planned, and path holds the types passed on the way: a struct may embed
// a pointer to itself.
func (d *Decoder) collect(p *structPlan, t reflect.Type, index []int, path []reflect.Type) error {
	if slices.Contains(path, t) {
		return nil
	}
	path = append(path, t)
	for i := range t.NumField() {
		f := t.Field(i)
		raw, tagged := f.Tag.Lookup(d.tag)
		name, _, _ := strings.Cut(raw, ",")
		if tagged && (raw == "" || name == "-") {
			continue
		}
		at := append(slices.Clone(index), i)
		if embedded := embeddedStruct(f); embedded != nil {
			if err := d.collect(p, embedded, at, path); err != nil {
				return err
			}
			continue
		}
		if !tagged || !f.IsExported() {
			continue
		}
		set := setterFor(f.Type)
		if set == nil {
			return fmt.Errorf("form: field %s.%s with tag %s has unsupported type %s", t, f.Name, d.tag, f.Type)
		}
		if name == "" {
			name = f.Name
		}
		if d.key != nil {
			name = d.key(name)
		}
		p.fields = append(p.fields, field{key: name, index: at, set: set})
	}
	return nil
}

// embeddedStruct returns the struct type f embeds, directly or by pointer, or
// nil. An embedded time.Time is a value, not a struct to flatten.
func embeddedStruct(f reflect.StructField) reflect.Type {
	t := f.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if !f.Anonymous || t.Kind() != reflect.Struct || t == timeType {
		return nil
	}
	return t
}

var (
	timeType  = reflect.TypeFor[time.Time]()
	bytesType = reflect.TypeFor[[]byte]()
)

// setter stores the values of a key, of which there is at least one.
type setter func(v reflect.Value, values []string) error

// setterFor returns nil for a type that cannot be bound.
func setterFor(t reflect.Type) setter {
	if parse := parserFor(t); parse != nil {
		return func(v reflect.Value, values []string) error {
			_, err := parse(v, values[0])
			return err
		}
	}
	if t.Kind() != reflect.Slice {
		return nil
	}
	parse := parserFor(t.Elem())
	if parse == nil {
		return nil
	}
	return func(v reflect.Value, values []string) error {
		n := v.Len()
		s := reflect.MakeSlice(t, n+len(values), n+len(values))
		reflect.Copy(s, v)
		for i, value := range values {
			if _, err := parse(s.Index(n+i), value); err != nil {
				return err
			}
		}
		v.Set(s)
		return nil
	}
}

// parser stores one value and reports whether it did: an empty number or time
// is no value.
type parser func(v reflect.Value, s string) (bool, error)

// parserFor returns nil for a type that is not built from a single value.
func parserFor(t reflect.Type) parser {
	switch t {
	case timeType:
		return parseTime
	case bytesType:
		return func(v reflect.Value, s string) (bool, error) {
			v.SetBytes([]byte(s))
			return true, nil
		}
	}
	switch t.Kind() {
	case reflect.String:
		return func(v reflect.Value, s string) (bool, error) {
			v.SetString(s)
			return true, nil
		}
	case reflect.Bool:
		return parseBool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return parseInt
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return parseUint
	case reflect.Float32, reflect.Float64:
		return parseFloat
	case reflect.Pointer:
		parse := parserFor(t.Elem())
		if parse == nil {
			return nil
		}
		return func(v reflect.Value, s string) (bool, error) {
			if !v.IsNil() {
				return parse(v.Elem(), s)
			}
			p := reflect.New(t.Elem())
			ok, err := parse(p.Elem(), s)
			if ok {
				v.Set(p)
			}
			return ok, err
		}
	}
	return nil
}

func parseTime(v reflect.Value, s string) (bool, error) {
	if s == "" {
		return false, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return false, err
	}
	v.Set(reflect.ValueOf(t))
	return true, nil
}

// parseBool also takes what an HTML checkbox and people send.
func parseBool(v reflect.Value, s string) (bool, error) {
	switch s {
	case "on", "yes", "ok":
		v.SetBool(true)
		return true, nil
	case "", "off", "no":
		v.SetBool(false)
		return true, nil
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return false, err
	}
	v.SetBool(b)
	return true, nil
}

func parseInt(v reflect.Value, s string) (bool, error) {
	if s == "" {
		return false, nil
	}
	n, err := strconv.ParseInt(s, 10, v.Type().Bits())
	if err != nil {
		return false, err
	}
	v.SetInt(n)
	return true, nil
}

func parseUint(v reflect.Value, s string) (bool, error) {
	if s == "" {
		return false, nil
	}
	n, err := strconv.ParseUint(s, 10, v.Type().Bits())
	if err != nil {
		return false, err
	}
	v.SetUint(n)
	return true, nil
}

func parseFloat(v reflect.Value, s string) (bool, error) {
	if s == "" {
		return false, nil
	}
	n, err := strconv.ParseFloat(s, v.Type().Bits())
	if err != nil {
		return false, err
	}
	v.SetFloat(n)
	return true, nil
}
