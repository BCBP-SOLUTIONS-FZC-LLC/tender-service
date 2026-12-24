package lifecycle

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestErasureInputCheckNamesTheFieldsOfTheKind(t *testing.T) {
	id, ref := uuid.New(), "LEGAL-1"
	partner, sender, bogus := OwnerTenderPartner, OwnerHandoverSender, "other"
	base := func(in ErasureInput) ErasureInput {
		in.Basis, in.Reference = BasisDataSubject, "R-1"
		return in
	}
	cases := []struct {
		name   string
		in     ErasureInput
		fields []string
	}{
		{name: "a user", in: base(ErasureInput{SubjectKind: SubjectUser, UserID: &id})},
		{name: "a user with fields of other kinds", in: base(ErasureInput{SubjectKind: SubjectUser, UserID: &id, OwnerKind: &partner, OwnerID: &id,
			EntryID: &id, TenderID: &id, DocumentVersionID: &id, LegalDeterminationRef: &ref}),
			fields: []string{"owner_kind", "owner_id", "entry_id", "tender_id", "document_version_id", "legal_determination_ref"}},
		{name: "a user without an id", in: base(ErasureInput{SubjectKind: SubjectUser}), fields: []string{"user_id"}},
		{name: "a partner contact", in: base(ErasureInput{SubjectKind: SubjectContact, OwnerKind: &partner, OwnerID: &id, EntryID: &id})},
		{name: "a handover sender is a valid body", in: base(ErasureInput{SubjectKind: SubjectContact, OwnerKind: &sender, OwnerID: &id, EntryID: &id})},
		{name: "a contact with the fields of another kind", in: base(ErasureInput{SubjectKind: SubjectContact, OwnerKind: &partner, OwnerID: &id, EntryID: &id,
			UserID: &id, TenderID: &id, DocumentVersionID: &id, LegalDeterminationRef: &ref}),
			fields: []string{"user_id", "tender_id", "document_version_id", "legal_determination_ref"}},
		{name: "a contact with an unknown owner kind and no ids", in: base(ErasureInput{SubjectKind: SubjectContact, OwnerKind: &bogus}),
			fields: []string{"owner_kind", "owner_id", "entry_id"}},
		{name: "a contact with no owner kind", in: base(ErasureInput{SubjectKind: SubjectContact, OwnerID: &id, EntryID: &id}), fields: []string{"owner_kind"}},
		{name: "a document version", in: base(ErasureInput{SubjectKind: SubjectDocumentVersion, TenderID: &id, DocumentVersionID: &id, LegalDeterminationRef: &ref})},
		{name: "a document version with the fields of another kind", in: base(ErasureInput{SubjectKind: SubjectDocumentVersion, TenderID: &id,
			DocumentVersionID: &id, LegalDeterminationRef: &ref, UserID: &id, OwnerKind: &partner, OwnerID: &id, EntryID: &id}),
			fields: []string{"user_id", "owner_kind", "owner_id", "entry_id"}},
		{name: "a document version with no determination", in: base(ErasureInput{SubjectKind: SubjectDocumentVersion, TenderID: &id, DocumentVersionID: &id}),
			fields: []string{"legal_determination_ref"}},
		{name: "a document version with no ids", in: base(ErasureInput{SubjectKind: SubjectDocumentVersion, LegalDeterminationRef: &ref}),
			fields: []string{"tender_id", "document_version_id"}},
		{name: "a document version with a long determination", in: base(ErasureInput{SubjectKind: SubjectDocumentVersion, TenderID: &id, DocumentVersionID: &id,
			LegalDeterminationRef: prvPtr(strings.Repeat("x", 101))}), fields: []string{"legal_determination_ref"}},
		{name: "an unknown subject kind", in: base(ErasureInput{SubjectKind: "robot"}), fields: []string{"subject_kind"}},
		{name: "a basis that is not known and a blank reference", in: ErasureInput{SubjectKind: SubjectUser, UserID: &id, Basis: "whim", Reference: "  "},
			fields: []string{"basis", "reference"}},
		{name: "a reference of 100 characters", in: ErasureInput{SubjectKind: SubjectUser, UserID: &id, Basis: BasisLegalInstruction, Reference: strings.Repeat("é", 100)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.Check()

			if len(c.fields) == 0 {
				require.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.ValidationFailed, e.Code)
			var got []string
			for _, f := range e.Fields {
				got = append(got, f.Field)
			}
			assert.ElementsMatch(t, c.fields, got)
		})
	}
}

func prvPtr[T any](v T) *T { return &v }

func TestSubjectAccessInputCheck(t *testing.T) {
	cases := []struct {
		name   string
		in     SubjectAccessInput
		fields []string
	}{
		{name: "a user and a reference", in: SubjectAccessInput{UserID: uuid.New(), Reference: "R"}},
		{name: "nothing", fields: []string{"user_id", "reference"}},
		{name: "a reference of 101 characters", in: SubjectAccessInput{UserID: uuid.New(), Reference: strings.Repeat("x", 101)}, fields: []string{"reference"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.in.Check()

			if len(c.fields) == 0 {
				require.NoError(t, err)
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok)
			var got []string
			for _, f := range e.Fields {
				got = append(got, f.Field)
			}
			assert.ElementsMatch(t, c.fields, got)
		})
	}
}

func TestPrivacyRequestSubjectIDIsTheKindsSubject(t *testing.T) {
	user, entry, version := uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name string
		r    PrivacyRequest
		want uuid.UUID
	}{
		{name: "a user", r: PrivacyRequest{SubjectKind: SubjectUser, SubjectUserID: &user}, want: user},
		{name: "a contact", r: PrivacyRequest{SubjectKind: SubjectContact, ContactEntryID: &entry}, want: entry},
		{name: "a document version", r: PrivacyRequest{SubjectKind: SubjectDocumentVersion, DocumentVersionID: &version}, want: version},
		{name: "an unknown kind", r: PrivacyRequest{SubjectKind: "robot"}, want: uuid.Nil},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, c.r.SubjectID(), c.name)
	}
}

func TestTombstoneIsRecognisedAndNothingElseIs(t *testing.T) {
	req := uuid.New()
	cases := []struct {
		name  string
		plain []byte
		want  bool
	}{
		{name: "a tombstone", plain: Tombstone(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), req), want: true},
		{name: "a comment", plain: []byte(`{"body":"x"}`)},
		{name: "plain text", plain: []byte(`hello`)},
		{name: "a half tombstone", plain: []byte(`{"erased_at":"2026-12-15T00:00:00Z"}`)},
		{name: "a text that is a JSON string", plain: []byte(`"erased_at"`)},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, IsTombstone(c.plain), c.name)
	}
}

func TestPrivacyFactsAndEvents(t *testing.T) {
	user, owner, entry := uuid.New(), uuid.New(), uuid.New()
	kind := OwnerTenderPartner
	r := PrivacyRequest{ID: uuid.New(), TenantID: uuid.New(), SubjectKind: SubjectContact, ContactOwnerKind: &kind, ContactOwnerID: &owner, ContactEntryID: &entry,
		Reference: "R", RequestedBy: user, Basis: prvPtr(BasisDataSubject)}
	counts := map[string]int64{"comment": 2}

	applied := ErasureAppliedEvent(r, counts)
	assert.Equal(t, "tender_partner", applied["owner_kind"])
	assert.Equal(t, owner, applied["owner_id"])
	assert.Equal(t, entry, applied["subject_id"])
	assert.Equal(t, map[string]any{"comment": int64(2)}, applied["counts"])
	assert.Equal(t, r.ID, ErasureAppliedFacts(r, counts)["request_id"])

	r.SubjectKind, r.ContactOwnerKind, r.SubjectUserID = SubjectUser, nil, &user
	assert.NotContains(t, ErasureAppliedEvent(r, counts), "owner_kind")

	requested := ErasureRequestedFacts(r, "2026-12-15T09:00:00Z")
	assert.Equal(t, "2026-12-15T09:00:00Z", requested["auth_time"])
	assert.Equal(t, r.ID, ErasureRequestedEvent(r)["request_id"])
	assert.Equal(t, "2026-12-15T09:00:00Z", SubjectAccessRequestedFacts(r, "2026-12-15T09:00:00Z")["auth_time"])
	done := SubjectAccessCompletedFacts(r, time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC), "abc")
	assert.Equal(t, "abc", done["export_sha256"])
	assert.Equal(t, "tenants/"+r.TenantID.String()+"/privacy/"+r.ID.String()+"/export.json", ExportObjectKeyOf(r.TenantID, r.ID))

	tender := uuid.New()
	ref := "court-1"
	r.SubjectKind, r.SubjectUserID, r.ContactOwnerKind, r.ContactOwnerID, r.ContactEntryID = SubjectContact, nil, &kind, &owner, &entry
	r.TenderID, r.LegalDeterminationRef = &tender, &ref
	r.CreatedAt = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	assert.Equal(t, map[string]any{"request_id": r.ID, "subject_kind": SubjectContact, "subject_id": entry, "basis": BasisDataSubject, "reference": "R",
		"requested_by": user, "auth_time": "at", "owner_kind": kind, "owner_id": owner, "tender_id": tender}, ErasureRequestedFacts(r, "at"))
	assert.Equal(t, map[string]any{"request_id": r.ID, "subject_kind": SubjectContact, "subject_id": entry, "reference": "R",
		"requested_by_subject_id": user, "basis": BasisDataSubject, "requested_at": "2026-12-15T09:00:00Z", "owner_kind": kind, "owner_id": owner,
		"entry_id": entry, "tender_id": tender, "legal_determination_ref": ref}, ErasureRequestedEvent(r))
	assert.Equal(t, map[string]any{"request_id": r.ID, "subject_kind": SubjectContact, "counts": map[string]any{"comment": int64(2)}},
		ErasureAppliedFacts(r, counts))
	assert.Equal(t, map[string]any{"request_id": r.ID, "subject_id": entry, "reference": "R", "requested_by": user, "auth_time": "at"},
		SubjectAccessRequestedFacts(r, "at"))
	assert.Equal(t, map[string]any{"request_id": r.ID, "subject_id": entry, "export_expires_at": "2027-01-14T00:00:00.000000Z", "export_sha256": "abc"},
		SubjectAccessCompletedFacts(r, time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC), "abc"))
}

func TestPrivacyEntriesRefuseAFieldOutsideTheirShape(t *testing.T) {
	for _, entryType := range []string{EntryErasureRequested, EntryErasureApplied, EntrySubjectAccessRequested, EntrySubjectAccessCompleted} {
		draft := evidence.Draft{ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC),
			EntryType: entryType, Actor: evidence.Actor{Kind: evidence.ActorSystem}, Payload: map[string]any{"request_id": uuid.New()}}
		require.NoError(t, evidence.Validate(draft), entryType)
		draft.Payload["email"] = "a@example.test"
		require.ErrorIs(t, evidence.Validate(draft), evidence.ErrUnknownField, entryType)
	}
}

func TestParseErasureRequestedRebuildsTheRequestOfEachSubjectKind(t *testing.T) {
	tenant, admin, subject, owner, tender := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	created := time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)
	base := func(kind string) PrivacyRequest {
		return PrivacyRequest{ID: uuid.New(), TenantID: tenant, Kind: PrivacyKindErasure, State: PrivacyPending, SubjectKind: kind,
			Basis: prvPtr(BasisLegalInstruction), Reference: "R-1", RequestedBy: admin, CreatedAt: created}
	}
	user := base(SubjectUser)
	user.SubjectUserID = &subject
	contact := base(SubjectContact)
	contact.ContactOwnerKind, contact.ContactOwnerID, contact.ContactEntryID = prvPtr(OwnerTenderPartner), &owner, &subject
	version := base(SubjectDocumentVersion)
	version.TenderID, version.DocumentVersionID, version.LegalDeterminationRef = &tender, &subject, prvPtr("LEGAL-9")

	for _, want := range []PrivacyRequest{user, contact, version} {
		t.Run(want.SubjectKind, func(t *testing.T) {
			raw, err := json.Marshal(ErasureRequestedEvent(want))
			require.NoError(t, err)
			got, err := ParseErasureRequested(tenant, raw)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestParseErasureRequestedToleratesExtraKeysAndAMissingRequestedAt(t *testing.T) {
	id, admin, subject := uuid.New(), uuid.New(), uuid.New()
	raw := `{"request_id":"` + id.String() + `","subject_kind":"user","subject_id":"` + subject.String() + `","reference":"R","basis":"data_subject_request",
		"requested_by_subject_id":"` + admin.String() + `","added_by_the_audit_log":true}`
	got, err := ParseErasureRequested(uuid.New(), []byte(raw))
	require.NoError(t, err)
	assert.Equal(t, id, got.ID)
	assert.Equal(t, admin, got.RequestedBy)
	assert.True(t, got.CreatedAt.IsZero())
}

func TestParseErasureRequestedRefusesAPayloadThatDoesNotDescribeARequest(t *testing.T) {
	id, admin, subject := uuid.NewString(), uuid.NewString(), uuid.NewString()
	user := func(edit func(map[string]any)) string {
		p := map[string]any{"request_id": id, "subject_kind": "user", "subject_id": subject, "reference": "R", "basis": "data_subject_request",
			"requested_by_subject_id": admin}
		edit(p)
		raw, _ := json.Marshal(p)
		return string(raw)
	}
	cases := []struct {
		name, payload, reason string
	}{
		{"not JSON", `{`, ""},
		{"no request id", user(func(p map[string]any) { delete(p, "request_id") }), "request_id"},
		{"no requester", user(func(p map[string]any) { delete(p, "requested_by_subject_id") }), "requested_by_subject_id"},
		{"an unknown basis", user(func(p map[string]any) { p["basis"] = "whim" }), "basis"},
		{"an unknown subject kind", user(func(p map[string]any) { p["subject_kind"] = "company" }), "subject_kind"},
		{"a user with no subject", user(func(p map[string]any) { delete(p, "subject_id") }), "user_id"},
		{"a document version with no tender", user(func(p map[string]any) {
			p["subject_kind"], p["legal_determination_ref"] = "document_version", "L"
		}), "tender_id"},
		{"a contact with no owner", user(func(p map[string]any) { p["subject_kind"] = "contact" }), "owner_id"},
		{"a reference that is empty", user(func(p map[string]any) { p["reference"] = " " }), "reference"},
		{"a request id that is no uuid", user(func(p map[string]any) { p["request_id"] = "x" }), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseErasureRequested(uuid.New(), []byte(tc.payload))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.reason)
		})
	}
}
