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
		{SubmissionRevisedOffer, lifecycle.StateActive, ""},
		{SubmissionRevisedOffer, lifecycle.StateSubmitted, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionVendorPackage, lifecycle.StateActive, ""},
		{SubmissionVendorPackage, lifecycle.StateSubmitted, ""},
		{SubmissionVendorPackage, lifecycle.StateWon, ""},
		{SubmissionVendorPackage, lifecycle.StateContracted, "TENDER_CLOSED"},
		{SubmissionVendorPackage, lifecycle.StateAssessing, "SUBMISSION_NOT_ALLOWED_IN_STATE"},
		{SubmissionVendorPackage, lifecycle.StateLost, "TENDER_CLOSED"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, codeOf(SubmissionState(tt.kind, tt.state)), "%s in %s", tt.kind, tt.state)
	}
}

func TestCurrentOffer(t *testing.T) {
	technical, commercial, first, second := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	mains := []OfferRecord{{ID: technical, Kind: SubmissionMainOffer}, {ID: commercial, Kind: SubmissionMainOffer}}
	tests := []struct {
		name    string
		records []OfferRecord
		want    []uuid.UUID
	}{
		{name: "no offer", records: nil, want: []uuid.UUID{}},
		{name: "the main-offer records", records: mains, want: []uuid.UUID{technical, commercial}},
		{name: "the latest revised offer", records: append(slices.Clone(mains), OfferRecord{ID: first, Kind: SubmissionRevisedOffer},
			OfferRecord{ID: second, Kind: SubmissionRevisedOffer}), want: []uuid.UUID{second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CurrentOffer(tt.records))
		})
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

func TestCheckProof_ProofKindMustFitTheChannel(t *testing.T) {
	proof := uuid.New()
	kind := func(s string) *string { return &s }
	tests := []struct {
		name    string
		kind    SubmissionKind
		channel string
		proof   *uuid.UUID
		pk      *string
		want    string
	}{
		{"portal with a portal receipt", SubmissionMainOffer, "portal", &proof, kind(ProofPortalReceipt), ""},
		{"email with the email and its receipt", SubmissionMainOffer, "email", &proof, kind(ProofEmailWithReceipt), ""},
		{"hand delivery with a courier receipt", SubmissionMainOffer, "physical_delivery", &proof, kind(ProofCourierReceipt), ""},
		{"hand delivery with a signed and stamped receipt", SubmissionMainOffer, "physical_delivery", &proof, kind(ProofSignedStampedReceipt), ""},
		{"a revised offer with a fitting kind", SubmissionRevisedOffer, "portal", &proof, kind(ProofPortalReceipt), ""},
		{"a main offer with a proof and no kind", SubmissionMainOffer, "portal", &proof, nil, "PROOF_OF_DELIVERY_REQUIRED"},
		{"portal with an email receipt", SubmissionMainOffer, "portal", &proof, kind(ProofEmailWithReceipt), "PROOF_OF_DELIVERY_REQUIRED"},
		{"email with a courier receipt", SubmissionMainOffer, "email", &proof, kind(ProofCourierReceipt), "PROOF_OF_DELIVERY_REQUIRED"},
		{"hand delivery with a portal receipt", SubmissionMainOffer, "physical_delivery", &proof, kind(ProofPortalReceipt), "PROOF_OF_DELIVERY_REQUIRED"},
		{"a revised offer with a kind that does not fit", SubmissionRevisedOffer, "email", &proof, kind(ProofPortalReceipt), "PROOF_OF_DELIVERY_REQUIRED"},
		{"a revised offer with a proof and no kind", SubmissionRevisedOffer, "email", &proof, nil, "PROOF_OF_DELIVERY_REQUIRED"},
		{"another record with a fitting kind", SubmissionClientLetter, "email", &proof, kind(ProofEmailWithReceipt), ""},
		{"another record with a kind that does not fit", SubmissionClientLetter, "email", &proof, kind(ProofPortalReceipt), "PROOF_OF_DELIVERY_REQUIRED"},
		{"another record with a proof and no kind", SubmissionClarification, "portal", &proof, nil, "PROOF_OF_DELIVERY_REQUIRED"},
		{"another record with neither", SubmissionClientLetter, "email", nil, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := SubmissionBody{Kind: tt.kind, Channel: tt.channel, ProofDocumentVersion: tt.proof, ProofKind: tt.pk}
			assert.Equal(t, tt.want, codeOf(b.CheckProof()))
		})
	}
}

func TestCheckProof_OfferWithoutProof_AnswersProofRequiredWhateverTheKind(t *testing.T) {
	pk := ProofPortalReceipt
	for _, kind := range []SubmissionKind{SubmissionMainOffer, SubmissionRevisedOffer} {
		for _, given := range []*string{nil, &pk} {
			b := SubmissionBody{Kind: kind, Channel: "portal", ProofKind: given}
			err := b.CheckProof()
			assert.Equal(t, "PROOF_OF_DELIVERY_REQUIRED", codeOf(err), "%s with kind %v", kind, given)
		}
	}
}

func TestCheckProof_KindWithoutProofOnAnotherRecord_AnswersValidationFailedNamingTheField(t *testing.T) {
	pk := ProofPortalReceipt
	b := SubmissionBody{Kind: SubmissionClientLetter, Channel: "portal", ProofKind: &pk}

	err := b.CheckProof()

	assert.Equal(t, "VALIDATION_FAILED", codeOf(err))
	e, ok := errcode.As(err)
	if assert.True(t, ok) && assert.Len(t, e.Fields, 1) {
		assert.Equal(t, "proof_kind", e.Fields[0].Field)
	}
}

func TestCheckReturnables(t *testing.T) {
	cases := []struct {
		name        string
		kind        SubmissionKind
		hardStop    bool
		outstanding int
		want        string
	}{
		{"main offer, stop on, one outstanding", SubmissionMainOffer, true, 1, "RETURNABLES_OUTSTANDING"},
		{"revised offer, stop on, several outstanding", SubmissionRevisedOffer, true, 3, "RETURNABLES_OUTSTANDING"},
		{"main offer, stop on, none outstanding", SubmissionMainOffer, true, 0, ""},
		{"revised offer, stop on, none outstanding", SubmissionRevisedOffer, true, 0, ""},
		{"main offer, stop off, outstanding listed only", SubmissionMainOffer, false, 2, ""},
		{"revised offer, stop off, outstanding listed only", SubmissionRevisedOffer, false, 2, ""},
		{"client letter, stop on, outstanding", SubmissionClientLetter, true, 2, ""},
		{"clarification, stop on, outstanding", SubmissionClarification, true, 2, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckReturnables(tc.kind, tc.hardStop, tc.outstanding)

			assert.Equal(t, tc.want, codeOf(err))
		})
	}
}

func TestCheckEnvelope(t *testing.T) {
	group, other := uuid.New(), uuid.New()
	technical, commercial := EnvelopeTechnical, EnvelopeCommercial
	current := []EnvelopeRecord{{ID: uuid.New(), Envelope: EnvelopeTechnical, GroupID: group}}

	invalid := "ENVELOPE_INVALID"
	assert.NoError(t, CheckEnvelope(false, SubmissionMainOffer, nil, nil, nil), "single envelope, none given")
	assert.Equal(t, invalid, codeOf(CheckEnvelope(false, SubmissionMainOffer, &technical, &group, nil)), "single envelope takes none")
	assert.Equal(t, invalid, codeOf(CheckEnvelope(false, SubmissionMainOffer, &technical, nil, nil)), "both or neither")
	assert.Equal(t, invalid, codeOf(CheckEnvelope(true, SubmissionMainOffer, nil, nil, nil)), "two envelopes need one")
	assert.NoError(t, CheckEnvelope(true, SubmissionMainOffer, &commercial, &group, current))
	assert.Equal(t, invalid, codeOf(CheckEnvelope(true, SubmissionMainOffer, &technical, &group, current)), "once per group")
	assert.NoError(t, CheckEnvelope(true, SubmissionMainOffer, &technical, &other, current), "another group")
	bad := "legal"
	assert.Equal(t, invalid, codeOf(CheckEnvelope(true, SubmissionMainOffer, &bad, &group, nil)))
	assert.Equal(t, invalid, codeOf(CheckEnvelope(true, SubmissionEOI, &technical, &group, nil)), "only a main offer carries an envelope")
	assert.NoError(t, CheckEnvelope(true, SubmissionEOI, nil, nil, nil))

	assert.True(t, PairComplete(group, EnvelopeCommercial, current))
	assert.False(t, PairComplete(other, EnvelopeCommercial, current))
	assert.False(t, PairComplete(group, EnvelopeTechnical, current))
}
