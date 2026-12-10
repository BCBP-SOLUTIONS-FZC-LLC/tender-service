package lifecycle

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestSetKeyDate(t *testing.T) {
	first := time.Date(2027, 1, 15, 12, 0, 0, 0, time.UTC)
	var tender Tender
	prev, changed := tender.SetKeyDate(DeadlineSubmission, first)
	assert.True(t, changed)
	assert.Nil(t, prev)
	assert.Equal(t, first, *tender.SubmissionDeadline)

	_, changed = tender.SetKeyDate(DeadlineSubmission, first.In(time.FixedZone("x", 3600)))
	assert.False(t, changed, "the same instant is no change")
	prev, changed = tender.SetKeyDate(DeadlineSubmission, first.AddDate(0, 0, 7))
	assert.True(t, changed)
	assert.Equal(t, first, *prev)

	_, changed = tender.SetKeyDate(DeadlineOfferValidity, first)
	assert.True(t, changed)
	assert.Equal(t, first, *tender.OfferValidUntil)
	_, changed = tender.SetKeyDate(DeadlineClarification, first)
	assert.True(t, changed)
	_, changed = tender.SetKeyDate("security_validity", first)
	assert.False(t, changed, "a kind that is no Tender date")
}

func TestDeadlineMovedEvent(t *testing.T) {
	at, id := time.Now(), uuid.New()
	p := DeadlineMovedEvent(id, DeadlineSubmission, SourcePersonCorrection, nil, at, at)
	assert.NotContains(t, p, "previous_at")
	assert.Equal(t, "person_correction", p["source"])
	assert.Contains(t, DeadlineMovedEvent(id, DeadlineSubmission, SourcePersonCorrection, &at, at, at), "previous_at")
}
