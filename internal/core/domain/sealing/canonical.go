package sealing

import (
	"bytes"
	"encoding/json"

	"github.com/gowebpki/jcs"
)

// Canonical serialises v as RFC 8785 JSON, the bytes a decision or Submission record seal covers (§7.4.1 step 1).
func Canonical(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return jcs.Transform(bytes.TrimRight(buf.Bytes(), "\n"))
}
