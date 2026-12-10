package sealing

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalFollowsRFC8785(t *testing.T) {
	in := json.RawMessage(`{"numbers":[333333333.33333329,1E30,4.50,2e-3,0.000000000000000000000000001],` +
		`"string":"\u20ac$\u000F\u000aA'\u0042\u0022\u005c\\\"\/","literals":[null,true,false]}`)
	got, err := Canonical(in)
	require.NoError(t, err)
	assert.Equal(t, `{"literals":[null,true,false],"numbers":[333333333.3333333,1e+30,4.5,0.002,1e-27],`+
		`"string":"€$\u000f\nA'B\"\\\\\"/"}`, string(got), "RFC 8785 §3.2.3")

	got, err = Canonical(json.RawMessage(`{"\u20ac":"e","\r":"r","\ufb33":"d","1":"1","\ud83d\ude00":"g","\u0080":"c","\u00f6":"o"}`))
	require.NoError(t, err)
	assert.Equal(t, "{\"\\r\":\"r\",\"1\":\"1\",\"\u0080\":\"c\",\"ö\":\"o\",\"€\":\"e\",\"😀\":\"g\",\"\ufb33\":\"d\"}", string(got),
		"keys sort by UTF-16 code units")
}

func TestCanonicalOfAGoValue(t *testing.T) {
	got, err := Canonical(struct {
		Zeta  string `json:"zeta"`
		Alpha int64  `json:"alpha"`
		HTML  string `json:"html"`
	}{Zeta: "z", Alpha: 7, HTML: "<a&b>"})
	require.NoError(t, err)
	assert.Equal(t, `{"alpha":7,"html":"<a&b>","zeta":"z"}`, string(got), "no HTML escaping, keys sorted")
}
