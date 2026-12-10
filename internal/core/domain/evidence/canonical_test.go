package evidence

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalJSON(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "members sorted, whitespace removed", in: `{ "b": 1, "a": [true, null, "x"] }`, want: `{"a":[true,null,"x"],"b":1}`},
		{name: "nested objects sorted", in: `{"z":{"y":2,"x":1},"a":{}}`, want: `{"a":{},"z":{"x":1,"y":2}}`},
		{name: "UTF-16 order puts a surrogate pair before U+FFFD", in: `{"�":2,"😀":1}`, want: `{"😀":1,"` + "�" + `":2}`},
		{name: "minimal escaping, no HTML escaping", in: `{"s":"<a&b> \"q\" \\ é \u0001"}`, want: `{"s":"<a&b> \"q\" \\ é \u0001"}`},
		{name: "control characters use their short forms", in: `{"s":"\b\f\n\r\t"}`, want: `{"s":"\b\f\n\r\t"}`},
		{name: "integer exponent form is normalised", in: `{"n":-0}`, want: `{"n":0}`},
		{name: "fraction refused", in: `{"n":1.5}`, wantErr: true},
		{name: "integer beyond 2^53 refused", in: `{"n":9007199254740993}`, wantErr: true},
		{name: "trailing data refused", in: `{} {}`, wantErr: true},
		{name: "malformed refused", in: `{`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CanonicalJSON([]byte(tt.in))
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestCanonicalGoValues(t *testing.T) {
	got, err := Canonical(map[string]any{"i": 3, "j": int64(-4), "n": json.Number("7")})
	require.NoError(t, err)
	assert.Equal(t, `{"i":3,"j":-4,"n":7}`, string(got))

	_, err = Canonical(map[string]any{"f": 1.5})
	assert.ErrorIs(t, err, ErrNotCanonicalizable)
	_, err = Canonical([]any{struct{}{}})
	assert.ErrorIs(t, err, ErrNotCanonicalizable)
}
