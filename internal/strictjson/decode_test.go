package strictjson

import "testing"

func TestDecode(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		valid       bool
	}{
		{"nested object", `{"items":[{"name":"one"},{"name":"two"}]}`, true},
		{"root duplicate", `{"items":[],"items":[]}`, false},
		{"nested duplicate", `{"items":[{"name":"one","name":"two"}]}`, false},
		{"unknown field", `{"other":[]}`, false},
		{"trailing value", `{"items":[]} {}`, false},
		{"malformed array", `{"items":[,]}`, false},
		{"malformed object", `{"items":}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst struct {
				Items []struct{ Name string }
			}
			err := Decode([]byte(tc.input), &dst)
			if (err == nil) != tc.valid {
				t.Fatalf("Decode returned %v, want valid %t", err, tc.valid)
			}
		})
	}
}
