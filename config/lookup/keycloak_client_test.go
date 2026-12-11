package lookup

import "testing"

// JSON credentials may carry client_timeout as a string; this must not panic (see #442).
func TestTryGetInt(t *testing.T) {
	cases := map[string]struct {
		in   map[string]any
		want int
	}{
		"Missing":       {in: map[string]any{}, want: 15},
		"Int":           {in: map[string]any{"client_timeout": 20}, want: 20},
		"Float64":       {in: map[string]any{"client_timeout": float64(20)}, want: 20},
		"String":        {in: map[string]any{"client_timeout": "20"}, want: 20},
		"InvalidString": {in: map[string]any{"client_timeout": "abc"}, want: 15},
		"OtherType":     {in: map[string]any{"client_timeout": true}, want: 15},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tryGetInt(tc.in, "client_timeout", 15); got != tc.want {
				t.Errorf("tryGetInt() = %d, want %d", got, tc.want)
			}
		})
	}
}
