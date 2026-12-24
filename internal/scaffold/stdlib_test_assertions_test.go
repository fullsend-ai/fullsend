package scaffold

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

type stdlibChecks struct {
	fatal bool
}

var (
	check = stdlibChecks{}
	must  = stdlibChecks{fatal: true}
)

func (h stdlibChecks) fail(t testing.TB, format string, args ...any) {
	t.Helper()
	if h.fatal {
		t.Fatalf(format, args...)
		return
	}
	t.Errorf(format, args...)
}

func assertionMessage(args []any) string {
	if len(args) == 0 {
		return ""
	}
	if format, ok := args[0].(string); ok {
		if len(args) == 1 {
			return format
		}
		return fmt.Sprintf(format, args[1:]...)
	}
	return fmt.Sprint(args...)
}

func (h stdlibChecks) Equal(t testing.TB, want, got any, message ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		h.fail(t, "want %#v, got %#v%s", want, got, suffix(message))
	}
}

func (h stdlibChecks) NotEqual(t testing.TB, want, got any, message ...any) {
	t.Helper()
	if reflect.DeepEqual(want, got) {
		h.fail(t, "did not want %#v%s", got, suffix(message))
	}
}

func (h stdlibChecks) True(t testing.TB, got bool, message ...any) {
	t.Helper()
	if !got {
		h.fail(t, "want true%s", suffix(message))
	}
}

func (h stdlibChecks) False(t testing.TB, got bool, message ...any) {
	t.Helper()
	if got {
		h.fail(t, "want false%s", suffix(message))
	}
}

func (h stdlibChecks) Zero(t testing.TB, got any, message ...any) {
	t.Helper()
	if got == nil {
		return
	}
	value := reflect.ValueOf(got)
	if !value.IsZero() {
		h.fail(t, "want zero value, got %#v%s", got, suffix(message))
	}
}

func (h stdlibChecks) Empty(t testing.TB, got any, message ...any) {
	t.Helper()
	if got == nil {
		return
	}
	value := reflect.ValueOf(got)
	switch value.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		if value.Len() == 0 {
			return
		}
	default:
		if value.IsZero() {
			return
		}
	}
	h.fail(t, "want empty value, got %#v%s", got, suffix(message))
}

func (h stdlibChecks) NotEmpty(t testing.TB, got any, message ...any) {
	t.Helper()
	if got == nil {
		h.fail(t, "want non-empty value%s", suffix(message))
		return
	}
	value := reflect.ValueOf(got)
	switch value.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		if value.Len() > 0 {
			return
		}
	default:
		if !value.IsZero() {
			return
		}
	}
	h.fail(t, "want non-empty value%s", suffix(message))
}

func (h stdlibChecks) Nil(t testing.TB, got any, message ...any) {
	t.Helper()
	if !isNil(got) {
		h.fail(t, "want nil, got %#v%s", got, suffix(message))
	}
}

func (h stdlibChecks) NotNil(t testing.TB, got any, message ...any) {
	t.Helper()
	if isNil(got) {
		h.fail(t, "want non-nil value%s", suffix(message))
	}
}

func (h stdlibChecks) Contains(t testing.TB, container, element any, message ...any) {
	t.Helper()
	if !containsValue(container, element) {
		h.fail(t, "want %#v to contain %#v%s", container, element, suffix(message))
	}
}

func (h stdlibChecks) NotContains(t testing.TB, container, element any, message ...any) {
	t.Helper()
	if containsValue(container, element) {
		h.fail(t, "did not want %#v to contain %#v%s", container, element, suffix(message))
	}
}

func (h stdlibChecks) Len(t testing.TB, got any, want int, message ...any) {
	t.Helper()
	value := reflect.ValueOf(got)
	if !value.IsValid() || (value.Kind() != reflect.Array && value.Kind() != reflect.Chan && value.Kind() != reflect.Map && value.Kind() != reflect.Slice && value.Kind() != reflect.String) {
		h.fail(t, "want length %d, got non-sized value %#v%s", want, got, suffix(message))
		return
	}
	if value.Len() != want {
		h.fail(t, "want length %d, got %d%s", want, value.Len(), suffix(message))
	}
}

func (h stdlibChecks) Greater(t testing.TB, got, want any, message ...any) {
	t.Helper()
	gotNumber, gotOK := numericValue(got)
	wantNumber, wantOK := numericValue(want)
	if !gotOK || !wantOK || gotNumber <= wantNumber {
		h.fail(t, "want %#v to be greater than %#v%s", got, want, suffix(message))
	}
}

func (h stdlibChecks) NoError(t testing.TB, err error, message ...any) {
	t.Helper()
	if err != nil {
		h.fail(t, "unexpected error: %v%s", err, suffix(message))
	}
}

func (h stdlibChecks) Error(t testing.TB, err error, message ...any) {
	t.Helper()
	if err == nil {
		h.fail(t, "want an error%s", suffix(message))
	}
}

func (h stdlibChecks) ErrorContains(t testing.TB, err error, want string, message ...any) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		h.fail(t, "want error containing %q, got %v%s", want, err, suffix(message))
	}
}

func (h stdlibChecks) EqualError(t testing.TB, err error, want string, message ...any) {
	t.Helper()
	if err == nil || err.Error() != want {
		h.fail(t, "want error %q, got %v%s", want, err, suffix(message))
	}
}

func (h stdlibChecks) ErrorAs(t testing.TB, err error, target any, message ...any) {
	t.Helper()
	if !errors.As(err, target) {
		h.fail(t, "error %v is not assignable to target%s", err, suffix(message))
	}
}

func (h stdlibChecks) JSONEq(t testing.TB, want, got string, message ...any) {
	t.Helper()
	var wantValue, gotValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		h.fail(t, "invalid expected JSON %q: %v%s", want, err, suffix(message))
		return
	}
	if err := json.Unmarshal([]byte(got), &gotValue); err != nil {
		h.fail(t, "invalid actual JSON %q: %v%s", got, err, suffix(message))
		return
	}
	if !reflect.DeepEqual(wantValue, gotValue) {
		h.fail(t, "want JSON %s, got %s%s", want, got, suffix(message))
	}
}

func (h stdlibChecks) FileExists(t testing.TB, path string, message ...any) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		h.fail(t, "expected file %q to exist: %v%s", path, err, suffix(message))
	}
}

func (h stdlibChecks) NoFileExists(t testing.TB, path string, message ...any) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		h.fail(t, "expected file %q not to exist%s", path, suffix(message))
	} else if !os.IsNotExist(err) {
		h.fail(t, "could not check path %q: %v%s", path, err, suffix(message))
	}
}

func (h stdlibChecks) NoDirExists(t testing.TB, path string, message ...any) {
	t.Helper()
	info, err := os.Stat(path)
	if err == nil && info.IsDir() {
		h.fail(t, "expected directory %q not to exist%s", path, suffix(message))
	} else if err != nil && !os.IsNotExist(err) {
		h.fail(t, "could not check directory %q: %v%s", path, err, suffix(message))
	}
}

func isNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func containsValue(container, element any) bool {
	if container == nil {
		return false
	}
	reflected := reflect.ValueOf(container)
	switch reflected.Kind() {
	case reflect.String:
		value, ok := element.(string)
		return ok && strings.Contains(reflected.String(), value)
	case reflect.Array, reflect.Slice:
		for index := 0; index < reflected.Len(); index++ {
			if reflect.DeepEqual(reflected.Index(index).Interface(), element) {
				return true
			}
		}
	case reflect.Map:
		key := reflect.ValueOf(element)
		if key.IsValid() && key.Type().AssignableTo(reflected.Type().Key()) {
			return reflected.MapIndex(key).IsValid()
		}
	}
	return false
}

func numericValue(value any) (float64, bool) {
	if value == nil {
		return 0, false
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(reflected.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(reflected.Uint()), true
	case reflect.Float32, reflect.Float64:
		return reflected.Float(), true
	default:
		return 0, false
	}
}

func suffix(message []any) string {
	if value := assertionMessage(message); value != "" {
		return ": " + value
	}
	return ""
}
