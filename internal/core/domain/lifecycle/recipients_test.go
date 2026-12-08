package lifecycle

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecipients(t *testing.T) {
	d1, d2, u1, u2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	t.Run("an ordinary Tender names the departments only", func(t *testing.T) {
		got := Recipients(false, []uuid.UUID{d1, d2}, []uuid.UUID{u1})
		assert.Equal(t, []map[string]any{
			{"kind": "department", "id": d1.String()}, {"kind": "department", "id": d2.String()},
		}, got)
	})
	t.Run("a restricted Tender names the grant holders only", func(t *testing.T) {
		got := Recipients(true, []uuid.UUID{d1}, []uuid.UUID{u1, u2})
		assert.Equal(t, []map[string]any{{"kind": "user", "id": u1.String()}, {"kind": "user", "id": u2.String()}}, got)
	})
	t.Run("no one qualifying gives an empty list, never null", func(t *testing.T) {
		for _, restricted := range []bool{false, true} {
			got := Recipients(restricted, nil, nil)
			require.NotNil(t, got)
			raw, err := json.Marshal(map[string]any{"recipients": got})
			require.NoError(t, err)
			assert.JSONEq(t, `{"recipients":[]}`, string(raw))
		}
	})
	t.Run("a nil department is not named", func(t *testing.T) {
		assert.Equal(t, []map[string]any{{"kind": "department", "id": d1.String()}}, Recipients(false, []uuid.UUID{uuid.Nil, d1}, nil))
	})
}
