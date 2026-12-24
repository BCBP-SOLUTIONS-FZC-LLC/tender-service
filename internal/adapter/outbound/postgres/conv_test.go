package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr[T any](v T) *T { return &v }

func TestConverters(t *testing.T) {
	id0 := uuid.New()
	assert.Equal(t, []string{id0.String()}, UUIDs([]uuid.UUID{id0}))
	assert.Equal(t, []string{}, UUIDs(nil))
	assert.Nil(t, FromText(Text(nil)))
	assert.Equal(t, "a", *FromText(Text(ptr("a"))))

	assert.Nil(t, FromInt4(Int4(nil)))
	version := 3
	assert.Equal(t, version, *FromInt4(Int4(&version)))

	assert.Nil(t, FromInt8(Int8(nil)))
	big := int64(1) << 40
	assert.Equal(t, big, *FromInt8(Int8(&big)))

	id := uuid.New()
	assert.Nil(t, FromUUID(UUID(nil)))
	assert.Equal(t, id, *FromUUID(UUID(&id)))

	for _, s := range []string{"12.50", "-3", "1234567890123456.99", "0.05"} {
		n, err := Numeric(&s)
		require.NoError(t, err)
		got := FromNumeric(n)
		require.NotNil(t, got, s)
		assert.Equal(t, s, *got, "decimals keep their digits")
	}
	n, err := Numeric(nil)
	require.NoError(t, err)
	assert.Nil(t, FromNumeric(n))
	_, err = Numeric(ptr("x"))
	assert.Error(t, err)

	d, err := Date(ptr("2026-12-03"))
	require.NoError(t, err)
	assert.Equal(t, "2026-12-03", *FromDate(d))
	d, err = Date(nil)
	require.NoError(t, err)
	assert.Nil(t, FromDate(d))
	_, err = Date(ptr("03/12/2026"))
	assert.Error(t, err)

	assert.Nil(t, FromInt2(Int2(nil)))
	assert.Equal(t, 40, *FromInt2(Int2(ptr(40))))

	now := time.Now().UTC()
	assert.Nil(t, FromTimestamp(Timestamp(nil)))
	assert.Equal(t, now, *FromTimestamp(Timestamp(&now)))
}
