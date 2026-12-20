// Package config binds hierarchical Go configuration structs to pflag flags.
// Required fields must be explicitly supplied, including fields with defaults.
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/pflag"
)

var durationType = reflect.TypeFor[time.Duration]()
var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

type field struct {
	name, usage      string
	value            reflect.Value
	required, secret bool
}

// Bind registers flags and applies defaults. The target must be a non-nil
// pointer to a struct. Nested struct pointers are allocated during binding.
// Schema errors are detected before any flags or target fields are changed.
func Bind(flags *pflag.FlagSet, target any) error {
	if flags == nil {
		return fmt.Errorf("config: nil flag set")
	}
	original, err := root(target)
	if err != nil {
		return err
	}
	scratch := reflect.New(original.Type()).Elem()
	scratch.Set(original)
	fields, err := inspect(scratch, "", map[reflect.Type]bool{}, true)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, f := range fields {
		if seen[f.name] || flags.Lookup(f.name) != nil {
			return fmt.Errorf("config: duplicate flag --%s", f.name)
		}
		seen[f.name] = true
	}
	original.Set(scratch)
	// Reinspect to bind directly to the committed target, including scalar fields.
	fields, _ = inspect(original, "", map[reflect.Type]bool{}, false)
	for _, f := range fields {
		v := &value{field: f}
		flags.Var(v, f.name, f.usage)
		flag := flags.Lookup(f.name)
		if f.value.Kind() == reflect.Bool {
			flag.NoOptDefVal = "true"
		}
		flag.Annotations = map[string][]string{"config.required": {strconv.FormatBool(f.required)}}
		if f.secret {
			flag.DefValue = ""
		}
	}
	return nil
}

// Validate checks explicit presence of required flags after parsing.
func Validate(flags *pflag.FlagSet, target any) error {
	if flags == nil {
		return fmt.Errorf("config: nil flag set")
	}
	v, err := root(target)
	if err != nil {
		return err
	}
	fields, err := inspect(v, "", map[reflect.Type]bool{}, false)
	if err != nil {
		return err
	}
	var missing []string
	for _, f := range fields {
		flag := flags.Lookup(f.name)
		if flag == nil {
			return fmt.Errorf("config: flag --%s is not bound", f.name)
		}
		if f.required && !flag.Changed {
			missing = append(missing, "--"+f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("config: required flags must be supplied: %s", strings.Join(missing, ", "))
	}
	return nil
}

func root(target any) (reflect.Value, error) {
	v := reflect.ValueOf(target)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("config: target must be a non-nil pointer to a struct")
	}
	return v.Elem(), nil
}

func inspect(v reflect.Value, prefix string, stack map[reflect.Type]bool, defaults bool) ([]field, error) {
	if stack[v.Type()] {
		return nil, fmt.Errorf("config: recursive struct at %s", prefix)
	}
	stack[v.Type()] = true
	defer delete(stack, v.Type())
	var fields []field
	for i := 0; i < v.NumField(); i++ {
		sf := v.Type().Field(i)
		fv := v.Field(i)
		name := sf.Tag.Get("config")
		if name == "-" {
			continue
		}
		if sf.PkgPath != "" {
			return nil, fmt.Errorf("config: unexported field %s", sf.Name)
		}
		if name == "" {
			name = kebab(sf.Name)
		}
		if !namePattern.MatchString(name) {
			return nil, fmt.Errorf("config: invalid name for field %s", sf.Name)
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		required, err := boolTag(sf, "required")
		if err != nil {
			return nil, err
		}
		secret, err := boolTag(sf, "secret")
		if err != nil {
			return nil, err
		}
		nested := fv.Kind() == reflect.Struct || (fv.Kind() == reflect.Pointer && fv.Type().Elem().Kind() == reflect.Struct)
		if nested {
			if _, ok := sf.Tag.Lookup("default"); ok || required || secret {
				return nil, fmt.Errorf("config: metadata default/required/secret belongs on leaf fields: --%s", path)
			}
			if fv.Kind() == reflect.Pointer && defaults {
				copy := reflect.New(fv.Type().Elem())
				if !fv.IsNil() {
					copy.Elem().Set(fv.Elem())
				}
				fv.Set(copy)
			}
			if fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					return nil, fmt.Errorf("config: unbound nested pointer --%s", path)
				}
				fv = fv.Elem()
			}
			children, err := inspect(fv, path, stack, defaults)
			if err != nil {
				return nil, err
			}
			fields = append(fields, children...)
			continue
		}
		if !supported(fv.Type()) {
			return nil, fmt.Errorf("config: unsupported type %s for --%s", fv.Type(), path)
		}
		f := field{path, sf.Tag.Get("usage"), fv, required, secret}
		if d, ok := sf.Tag.Lookup("default"); ok && defaults {
			if err := (&value{field: f}).Set(d); err != nil {
				return nil, fmt.Errorf("config: invalid default for --%s (%s)", path, fv.Type())
			}
		}
		fields = append(fields, f)
	}
	return fields, nil
}
func boolTag(sf reflect.StructField, key string) (bool, error) {
	s, ok := sf.Tag.Lookup(key)
	if !ok {
		return false, nil
	}
	b, err := strconv.ParseBool(s)
	if err != nil {
		return false, fmt.Errorf("config: invalid %s tag on %s", key, sf.Name)
	}
	return b, nil
}
func supported(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		return t.Elem().Kind() == reflect.Float64 || t.Elem().Kind() == reflect.Int || t.Elem().Kind() == reflect.Int64
	}
	if t == durationType {
		return true
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int64, reflect.Float64:
		return true
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return false
		}
		elem := t.Elem()
		if elem.Kind() != reflect.Struct {
			return elem.Kind() == reflect.String
		}
		for i := 0; i < elem.NumField(); i++ {
			f := elem.Field(i)
			if f.PkgPath != "" || !supported(f.Type) || f.Type.Kind() == reflect.Map {
				return false
			}
		}
		return true
	case reflect.Slice:
		return t == reflect.TypeOf([]string{})
	}
	return false
}
func kebab(s string) string {
	var out []rune
	r := []rune(s)
	for i, c := range r {
		if unicode.IsUpper(c) && i > 0 && (unicode.IsLower(r[i-1]) || (i+1 < len(r) && unicode.IsLower(r[i+1]))) {
			out = append(out, '-')
		}
		out = append(out, unicode.ToLower(c))
	}
	return string(out)
}

// containsNull rejects JSON null, which encoding/json otherwise silently
// accepts for scalar struct fields (leaving their zero values).
func containsNull(b []byte) bool {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return true
	}
	var visit func(any) bool
	visit = func(v any) bool {
		switch x := v.(type) {
		case nil:
			return true
		case map[string]any:
			for _, child := range x {
				if visit(child) {
					return true
				}
			}
		case []any:
			for _, child := range x {
				if visit(child) {
					return true
				}
			}
		}
		return false
	}
	return visit(v)
}

type value struct{ field field }

func (v *value) Type() string { return v.field.value.Type().String() }
func (v *value) String() string {
	if v.field.secret {
		return "[redacted]"
	}
	if v.field.value.Kind() == reflect.Map {
		b, _ := json.Marshal(v.field.value.Interface())
		return string(b)
	}
	return fmt.Sprint(v.field.value.Interface())
}
func (v *value) IsBoolFlag() bool { return v.field.value.Kind() == reflect.Bool }
func (v *value) Set(s string) error {
	f := v.field.value
	if f.Type() == durationType {
		d, e := time.ParseDuration(s)
		if e != nil {
			return fmt.Errorf("expected duration")
		}
		f.SetInt(int64(d))
		return nil
	}
	switch f.Kind() {
	case reflect.Map:
		// Decode into a fresh map: explicit flags replace, never merge, and
		// failed parsing must not mutate the target or its existing map.
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(s), &object) != nil || object == nil || containsNull([]byte(s)) {
			return fmt.Errorf("expected JSON object without null values")
		}
		fresh := reflect.New(f.Type())
		dec := json.NewDecoder(strings.NewReader(s))
		dec.DisallowUnknownFields()
		if err := dec.Decode(fresh.Interface()); err != nil {
			return fmt.Errorf("invalid JSON object: %w", err)
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return fmt.Errorf("expected one JSON object")
		}
		f.Set(fresh.Elem())
	case reflect.String:
		f.SetString(s)
	case reflect.Bool:
		b, e := strconv.ParseBool(s)
		if e != nil {
			return fmt.Errorf("expected boolean")
		}
		f.SetBool(b)
	case reflect.Int, reflect.Int64:
		n, e := strconv.ParseInt(s, 10, f.Type().Bits())
		if e != nil {
			return fmt.Errorf("expected %s", f.Type())
		}
		f.SetInt(n)
	case reflect.Float64:
		n, e := strconv.ParseFloat(s, 64)
		if e != nil {
			return fmt.Errorf("expected float64")
		}
		f.SetFloat(n)
	case reflect.Slice: // Match pflag's standard CSV string-slice parsing.
		holder := pflag.NewFlagSet("slice", pflag.ContinueOnError)
		var result []string
		holder.StringSliceVar(&result, "value", nil, "")
		if e := holder.Set("value", s); e != nil {
			return fmt.Errorf("expected comma-separated strings")
		}
		f.Set(reflect.ValueOf(result))
	}
	return nil
}
