package documents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddendumKeyRoundTrips(t *testing.T) {
	id := uuid.New()
	got, ok := ParseAddendumKey(AddendumKey(id))
	assert.True(t, ok)
	assert.Equal(t, id, got)
	assert.Equal(t, "addendum_acknowledged:"+id.String(), AddendumKey(id))
}

func TestParseAddendumKeyOfOtherKeys(t *testing.T) {
	_, ok := ParseAddendumKey("bid_bond")
	assert.False(t, ok, "a field of a version is no addendum key")
	_, ok = ParseAddendumKey("addendum_acknowledged")
	assert.False(t, ok, "the prefix without a colon")
	id, ok := ParseAddendumKey("addendum_acknowledged:not-a-version")
	assert.True(t, ok, "a key of this form with no Version id is still an addendum key")
	assert.Equal(t, uuid.Nil, id)
}

func TestAddendumAckIsAReturnableWithTheMovesOfAnyOther(t *testing.T) {
	ack := AddendumAck{VersionID: uuid.New(), Revision: 4}
	f := ack.Field()
	assert.True(t, f.Returnable())
	assert.Equal(t, ReturnableOutstanding, f.ReturnableStatus())
	assert.Equal(t, 4, f.Revision)
	assert.Equal(t, AddendumKey(ack.VersionID), f.Key)

	by, at := uuid.New(), time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	require.NoError(t, f.Mark(ReturnableSupplied, by, at))
	assert.Equal(t, ReturnableSupplied, f.ReturnableStatus())
	assert.Equal(t, &by, f.ReturnableMarkedBy)

	supplied := ReturnableSupplied
	marked := AddendumAck{VersionID: ack.VersionID, Mark: &supplied, MarkedBy: &by, MarkedAt: &at}.Field()
	assert.Equal(t, ReturnableSupplied, marked.ReturnableStatus())
	assert.Error(t, marked.Mark(ReturnableSupplied, by, at), "supplied to supplied is no move")
}

func TestAddendumMarkedFactsNameTheReturnableAndNoVersionOfKeyInformation(t *testing.T) {
	id := uuid.New()
	assert.Equal(t, map[string]any{"field_key": AddendumKey(id), "status": "supplied"}, AddendumMarkedFacts(id, "supplied"))
}
