package configuration

import (
	"encoding"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// convert turns a tree value into T. Scalars convert between kinds where
// lossless (YAML "5" or 5 into int, "true" into bool, strings into
// time.Duration or any encoding.TextUnmarshaler); composite T (slices,
// maps, structs) go through YAML. Never panics.
func convert[T any](v any) (T, error) {
	var zero T
	if t, ok := v.(T); ok {
		return t, nil
	}
	target := any(&zero)
	if tu, ok := target.(encoding.TextUnmarshaler); ok {
		if err := tu.UnmarshalText([]byte(fmt.Sprint(v))); err != nil {
			return zero, err
		}
		return zero, nil
	}
	switch p := target.(type) {
	case *time.Duration:
		d, err := toDuration(v)
		*p = d
		return zero, err
	case *string:
		if isScalar(v) {
			*p = fmt.Sprint(v)
			return zero, nil
		}
	}
	if isScalar(v) && isScalarKind(reflect.TypeOf(zero)) {
		return convertScalar[T](v)
	}
	return viaYAML[T](v)
}

func toDuration(v any) (time.Duration, error) {
	switch x := v.(type) {
	case string:
		return time.ParseDuration(x)
	case int:
		return time.Duration(x), nil
	}
	return 0, fmt.Errorf("not a duration: %v", v)
}

func isScalar(v any) bool {
	switch v.(type) {
	case string, int, int64, float64, bool:
		return true
	}
	return false
}

func isScalarKind(t reflect.Type) bool {
	if t == nil {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// convertScalar parses the value's text as the target kind.
func convertScalar[T any](v any) (T, error) {
	var zero T
	rv := reflect.ValueOf(&zero).Elem()
	s := fmt.Sprint(v)
	switch rv.Kind() {
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return zero, err
		}
		rv.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 0, rv.Type().Bits())
		if err != nil {
			return zero, err
		}
		rv.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(s, 0, rv.Type().Bits())
		if err != nil {
			return zero, err
		}
		rv.SetUint(n)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(s, rv.Type().Bits())
		if err != nil {
			return zero, err
		}
		rv.SetFloat(f)
	case reflect.String:
		rv.SetString(s)
	}
	return zero, nil
}

// viaYAML converts composite values by re-encoding.
func viaYAML[T any](v any) (T, error) {
	var zero T
	b, err := yaml.Marshal(v)
	if err != nil {
		return zero, err
	}
	if err := yaml.Unmarshal(b, &zero); err != nil {
		return zero, err
	}
	return zero, nil
}
