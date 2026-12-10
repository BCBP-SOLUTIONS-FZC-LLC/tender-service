package sealing

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func codeOf(err error) string {
	if e, ok := errcode.As(err); ok {
		return e.Code.Name()
	}
	return ""
}

func TestSubmissionStates(t *testing.T) {
	tests := []struct {
		kind  SubmissionKind
		state lifecycle.State
		want  string
	}{
		{SubmissionMainOffer, lifecycle.StateActive, ""},
		{SubmissionMainOffer, lifecycle.StateAssessing, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionMainOffer, lifecycle.StateLost, "TENDER_CLOSED"},
		{SubmissionEOI, lifecycle.StateAssessing, ""},
		{SubmissionPrequal, lifecycle.StateActive, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionClarification, lifecycle.StateWon, ""},
		{SubmissionClarification, lifecycle.StateOnHold, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionClientLetter, lifecycle.StateOnHold, ""},
		{SubmissionClientLetter, lifecycle.StateContracted, ""},
		{SubmissionClientLetter, lifecycle.StateReceived, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionRevisedOffer, lifecycle.StateActive, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, codeOf(SubmissionState(tt.kind, tt.state)), "%s in %s", tt.kind, tt.state)
	}
}

func TestCheckSentAt(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	received := now.Add(-time.Hour)
	assert.NoError(t, CheckSentAt(now, now, received))
	assert.NoError(t, CheckSentAt(now.Add(5*time.Minute), now, received), "up to 5 minutes ahead")
	assert.Equal(t, "VALIDATION_FAILED", codeOf(CheckSentAt(now.Add(6*time.Minute), now, received)))
	assert.Equal(t, "VALIDATION_FAILED", codeOf(CheckSentAt(received.Add(-time.Second), now, received)), "before the Tender arrived")
}

func TestSubmissionBodyShape(t *testing.T) {
	ok := SubmissionBody{Channel: "portal", ExternalInputs: []ExternalInput{{Name: "Price book"}}}
	assert.NoError(t, ok.CheckShape())
	atLimits := ok
	atLimits.ArtifactIDs = make([]uuid.UUID, 200)
	atLimits.ExternalInputs = slices.Repeat([]ExternalInput{{Name: "Price book"}}, 100)
	atLimits.AttachmentVersions = make([]uuid.UUID, 100)
	assert.NoError(t, atLimits.CheckShape(), "200 artifacts, 100 external inputs and 100 attachments are the limits of the API contract")
	for name, edit := range map[string]func(b *SubmissionBody){
		"a channel":         func(b *SubmissionBody) { b.Channel = "fax" },
		"many artifacts":    func(b *SubmissionBody) { b.ArtifactIDs = make([]uuid.UUID, 201) },
		"many inputs":       func(b *SubmissionBody) { b.ExternalInputs = make([]ExternalInput, 101) },
		"many attachments":  func(b *SubmissionBody) { b.AttachmentVersions = make([]uuid.UUID, 101) },
		"a nameless input":  func(b *SubmissionBody) { b.ExternalInputs = []ExternalInput{{}} },
		"a long input name": func(b *SubmissionBody) { b.ExternalInputs = []ExternalInput{{Name: strings.Repeat("a", 201)}} },
	} {
		b := ok
		edit(&b)
		assert.Equal(t, "VALIDATION_FAILED", codeOf(b.CheckShape()), name)
	}
}

func TestCheckEnvelope(t *testing.T) {
	group, other := uuid.New(), uuid.New()
	technical, commercial := EnvelopeTechnical, EnvelopeCommercial
	current := []EnvelopeRecord{{ID: uuid.New(), Envelope: EnvelopeTechnical, GroupID: group}}

	assert.NoError(t, CheckEnvelope(false, SubmissionMainOffer, nil, nil, nil), "single envelope, none given")
	assert.Error(t, CheckEnvelope(false, SubmissionMainOffer, &technical, &group, nil), "single envelope takes none")
	assert.Error(t, CheckEnvelope(false, SubmissionMainOffer, &technical, nil, nil), "both or neither")
	assert.Error(t, CheckEnvelope(true, SubmissionMainOffer, nil, nil, nil), "two envelopes need one")
	assert.NoError(t, CheckEnvelope(true, SubmissionMainOffer, &commercial, &group, current))
	assert.Error(t, CheckEnvelope(true, SubmissionMainOffer, &technical, &group, current), "once per group")
	assert.NoError(t, CheckEnvelope(true, SubmissionMainOffer, &technical, &other, current), "another group")
	bad := "legal"
	assert.Error(t, CheckEnvelope(true, SubmissionMainOffer, &bad, &group, nil))
	assert.Error(t, CheckEnvelope(true, SubmissionEOI, &technical, &group, nil), "only a main offer carries an envelope")
	assert.NoError(t, CheckEnvelope(true, SubmissionEOI, nil, nil, nil))

	assert.True(t, PairComplete(group, EnvelopeCommercial, current))
	assert.False(t, PairComplete(other, EnvelopeCommercial, current))
	assert.False(t, PairComplete(group, EnvelopeTechnical, current))
}
