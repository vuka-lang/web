package config

import (
	"encoding"
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

var (
	durationType = reflect.TypeFor[time.Duration]()
	urlType      = reflect.TypeFor[*url.URL]()
	textType     = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// assign sets dst from v: a file's value (string, int64, float64, bool,
// []any) or an environment variable's text. A string converts to any
// scalar, as an env var or an expanded ${VAR} does; a slice takes an
// array, or a comma-separated string. Errors never quote the value: it may
// be a secret.
func assign(dst reflect.Value, v any) error {
	t := dst.Type()
	if rv := reflect.ValueOf(v); rv.IsValid() && rv.Type() != reflect.TypeFor[string]() && rv.Type() != reflect.TypeFor[[]any]() {
		switch {
		case rv.Type().AssignableTo(t):
			dst.Set(rv)
			return nil
		case numeric(rv.Kind()) && numeric(t.Kind()) && t != durationType && rv.Type() != durationType:
			v = rv.Convert(reflect.TypeFor[float64]()).Interface()
			if numeric(t.Kind()) && t.Kind() != reflect.Float32 && t.Kind() != reflect.Float64 {
				f := v.(float64)
				if f != math.Trunc(f) {
					return fmt.Errorf("want an integer that fits a %s", t)
				}
				v = int64(f)
			}
		}
	}
	if s, ok := v.(string); ok {
		return fromString(dst, s)
	}
	switch {
	case t == durationType:
		return errors.New(`a duration is a string: "30s", "5m"`)
	case t.Kind() == reflect.Slice:
		items, ok := v.([]any)
		if !ok {
			return fmt.Errorf("want an array of %s", t.Elem())
		}
		out := reflect.MakeSlice(t, len(items), len(items))
		for i, it := range items {
			if err := assign(out.Index(i), it); err != nil {
				return fmt.Errorf("item %d: %w", i+1, err)
			}
		}
		dst.Set(out)
		return nil
	}
	switch t.Kind() {
	case reflect.Bool:
		b, ok := v.(bool)
		if !ok {
			return errors.New("want true or false")
		}
		dst.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, ok := v.(int64)
		if !ok || dst.OverflowInt(n) {
			return fmt.Errorf("want an integer that fits a %s", t)
		}
		dst.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, ok := v.(int64)
		if !ok || n < 0 || dst.OverflowUint(uint64(n)) {
			return fmt.Errorf("want a non-negative integer that fits a %s", t)
		}
		dst.SetUint(uint64(n))
	case reflect.Float32, reflect.Float64:
		switch n := v.(type) {
		case float64:
			dst.SetFloat(n)
		case int64:
			dst.SetFloat(float64(n))
		default:
			return errors.New("want a number")
		}
	case reflect.Interface:
		if t.NumMethod() != 0 {
			return fmt.Errorf("can't read a %s", t)
		}
		dst.Set(reflect.ValueOf(v))
	default:
		return fmt.Errorf("want a %s, not a %s", t, kindOf(v))
	}
	return nil
}

func kindOf(v any) string {
	switch v.(type) {
	case bool:
		return "boolean"
	case int64:
		return "integer"
	case float64:
		return "float"
	case []any:
		return "array"
	}
	return "string"
}

func fromString(dst reflect.Value, s string) error {
	t := dst.Type()
	bad := fmt.Errorf("not a valid %s", t)
	switch {
	case t == durationType:
		d, err := time.ParseDuration(s)
		if err != nil {
			return errors.New(`not a duration: write it like "30s" or "1h30m"`)
		}
		dst.SetInt(int64(d))
		return nil
	case t == urlType:
		u, err := url.Parse(s)
		if err != nil || u.Scheme == "" {
			return errors.New("not an absolute URL")
		}
		dst.Set(reflect.ValueOf(u))
		return nil
	case reflect.PointerTo(t).Implements(textType):
		if dst.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s)) != nil {
			return bad
		}
		return nil
	}
	switch t.Kind() {
	case reflect.String:
		dst.SetString(s)
	case reflect.Interface:
		if t.NumMethod() != 0 {
			return fmt.Errorf("can't read a %s", t)
		}
		dst.Set(reflect.ValueOf(s))
	case reflect.Bool:
		switch strings.ToLower(s) {
		case "1", "t", "true", "yes", "y", "on":
			dst.SetBool(true)
		case "0", "f", "false", "no", "n", "off":
			dst.SetBool(false)
		default:
			return errors.New("not a boolean")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, t.Bits())
		if err != nil {
			return bad
		}
		dst.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(s, 10, t.Bits())
		if err != nil {
			return bad
		}
		dst.SetUint(n)
	case reflect.Float32, reflect.Float64:
		n, err := strconv.ParseFloat(s, t.Bits())
		if err != nil || math.IsInf(n, 0) && !strings.Contains(strings.ToLower(s), "inf") {
			return bad
		}
		dst.SetFloat(n)
	case reflect.Slice:
		var items []any
		for _, it := range strings.Split(s, ",") {
			if it = strings.TrimSpace(it); it != "" {
				items = append(items, it)
			}
		}
		return assign(dst, items)
	default:
		return fmt.Errorf("can't read a %s", t)
	}
	return nil
}

// scalar reports whether a value of t is one key, not a table.
func scalar(t reflect.Type) bool {
	if t == durationType || t == urlType || reflect.PointerTo(t).Implements(textType) {
		return true
	}
	switch t.Kind() {
	case reflect.Struct, reflect.Map:
		return false
	}
	return true
}

func numeric(k reflect.Kind) bool { return k >= reflect.Int && k <= reflect.Float64 }
