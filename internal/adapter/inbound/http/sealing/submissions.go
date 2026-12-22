package sealing

import (
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// PackageWriter writes the Package a Package issue answers with. The Procurement module supplies it.
type PackageWriter func(c *gin.Context, tenderID, packageID uuid.UUID) (gin.H, error)

type submissionHandlers struct {
	svc      *svcseal.Submissions
	packages PackageWriter
}

func (h *submissionHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/submissions"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, Sealing: true, Handlers: []gin.HandlerFunc{h.record}},
		{Method: http.MethodGet, Path: base + "/:submission_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodGet, Path: base + "/:submission_id/content", Phase: 1, Handlers: []gin.HandlerFunc{h.content}},
		{Method: http.MethodPost, Path: base + "/:submission_id/correction", Phase: 1, Sealing: true, Handlers: []gin.HandlerFunc{h.correct}},
		{Method: http.MethodPost, Path: "/tenders/:tender_id/packages/:package_id/issue", Phase: 2, Sealing: true,
			Handlers: []gin.HandlerFunc{h.issue}},
	}
}

// packageIssueBody is the body of a Package issue (§7.5.2).
type packageIssueBody struct {
	Channel         *string                 `json:"channel"`
	SentAt          *time.Time              `json:"sent_at"`
	InvitationIDs   []uuid.UUID             `json:"invitation_ids"`
	AboutDocumentID *uuid.UUID              `json:"about_document_version_id"`
	AttachmentIDs   []uuid.UUID             `json:"attachment_document_version_ids"`
	ExternalInputs  []sealing.ExternalInput `json:"external_inputs"`
	RecordVersion   *int64                  `json:"record_version"`
}

// maxIssueInvitations bounds one issue's invitation list; a Package round holds a handful of invitations (LLD §4.6).
const maxIssueInvitations = 50

func issueIDsField(ids []uuid.UUID) *errcode.FieldError {
	if len(ids) > maxIssueInvitations {
		return &errcode.FieldError{Field: "invitation_ids", Message: "names more than 50 invitations"}
	}
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			return &errcode.FieldError{Field: "invitation_ids", Message: "names an invitation twice"}
		}
		seen[id] = true
	}
	return nil
}

func (b packageIssueBody) validate() error {
	bad := []*errcode.FieldError{web.Required("channel", b.Channel, 32)}
	if b.SentAt == nil {
		bad = append(bad, &errcode.FieldError{Field: "sent_at", Message: "is required"})
	}
	if b.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if b.InvitationIDs == nil {
		bad = append(bad, &errcode.FieldError{Field: "invitation_ids", Message: "is required"})
	}
	if f := issueIDsField(b.InvitationIDs); f != nil {
		bad = append(bad, f)
	}
	for _, in := range b.ExternalInputs {
		if !hexHash.MatchString(in.Hash) {
			bad = append(bad, &errcode.FieldError{Field: "external_inputs.hash", Message: "is not a lower-case SHA-256"})
		}
	}
	return web.Fields(bad...)
}

// issue records a Package issue and answers the record with the Package as it now stands (§7.5.2 step 10).
func (h *submissionHandlers) issue(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
	if !ok {
		return
	}
	raw, err := web.ReadBody(c)
	var key *write.Key
	if err == nil {
		key, err = web.IdempotencyKey(c, raw)
	}
	var req packageIssueBody
	if err == nil {
		err = web.DecodeJSON(raw, &req)
	}
	if err == nil {
		err = req.validate()
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	body := sealing.SubmissionBody{Channel: *req.Channel, SentAt: *req.SentAt, InvitationIDs: req.InvitationIDs,
		AboutDocumentVersion: req.AboutDocumentID, AttachmentVersions: req.AttachmentIDs, ExternalInputs: req.ExternalInputs}
	r, _, err := h.svc.IssuePackage(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.RecordVersion, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	pkg, err := h.packages(c, ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"submission": submissionJSON(r), "package": pkg})
}

func submissionKind(s string) bool {
	return slices.Contains(sealing.SubmissionKinds, sealing.SubmissionKind(s))
}

func (h *submissionHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := sealing.SubmissionFilter{Limit: web.ParseLimit(c, &bad), PackageID: web.QueryUUID(c, "package_id", &bad)}
	if k := c.Query("kind"); k != "" {
		if !submissionKind(k) {
			bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a Submission kind"})
		}
		kind := sealing.SubmissionKind(k)
		f.Kind = &kind
	}
	switch c.Query("include_corrected") {
	case "", "false":
	case "true":
		f.IncludeCorrected = true
	default:
		bad = append(bad, &errcode.FieldError{Field: "include_corrected", Message: "is not a boolean"})
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if after != nil {
		f.After = &sealing.Submission{SentAt: after.At, ID: after.ID}
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, r := range page {
		items[i] = submissionJSON(r)
	}
	next := nextCursor(more, func() string {
		last := page[len(page)-1]
		return web.EncodeCursor(last.SentAt, last.ID)
	})
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *submissionHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "submission_id")
	if !ok {
		return
	}
	r, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := submissionJSON(r)
	out["sealed_download_url"] = submissionContentPath(ids[0], r.ID)
	c.JSON(http.StatusOK, out)
}

func (h *submissionHandlers) content(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "submission_id")
	if !ok {
		return
	}
	out, err := h.svc.Content(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = out.Body.Close() }()
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": out.Name}))
	c.Header("Content-Type", out.MediaType)
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, out.Body)
}

// submissionContentPath is the content route of a record, which sealed_download_url names on the single-record read (§7.4.23 step 5).
func submissionContentPath(tenderID, submissionID uuid.UUID) string {
	return web.UserPrefix + "/tenders/" + tenderID.String() + "/submissions/" + submissionID.String() + "/content"
}

// submissionBody is the body of a recording or a correction. A correction states every field but the kind, envelope,
// group and package of the record it corrects, which it may repeat (§7.4.16 step 3).
type submissionBody struct {
	Kind                *string                 `json:"kind"`
	Channel             *string                 `json:"channel"`
	SentAt              *time.Time              `json:"sent_at"`
	Envelope            *string                 `json:"envelope"`
	SubmissionGroupID   *uuid.UUID              `json:"submission_group_id"`
	RevisesSubmissionID *uuid.UUID              `json:"revises_submission_id"`
	PackageID           *uuid.UUID              `json:"package_id"`
	AboutDocumentID     *uuid.UUID              `json:"about_document_version_id"`
	ProofDocumentID     *uuid.UUID              `json:"proof_document_version_id"`
	ProofKind           *string                 `json:"proof_kind"`
	SubmissionPackageID *uuid.UUID              `json:"submission_package_id"`
	IncludedArtifactIDs []uuid.UUID             `json:"included_artifact_ids"`
	ExternalInputs      []sealing.ExternalInput `json:"external_inputs"`
	AttachmentIDs       []uuid.UUID             `json:"attachment_document_version_ids"`
	InvitationIDs       []uuid.UUID             `json:"invitation_ids"`
	ClarificationIDs    []uuid.UUID             `json:"clarification_item_ids"`
}

func (b submissionBody) validate(create bool) error {
	bad := []*errcode.FieldError{web.Required("channel", b.Channel, 32)}
	if create && (b.Kind == nil || !submissionKind(*b.Kind)) {
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a Submission kind"})
	}
	if b.SentAt == nil {
		bad = append(bad, &errcode.FieldError{Field: "sent_at", Message: "is required"})
	}
	if b.Envelope != nil && *b.Envelope != sealing.EnvelopeTechnical && *b.Envelope != sealing.EnvelopeCommercial {
		bad = append(bad, &errcode.FieldError{Field: "envelope", Message: "is not an envelope"})
	}
	if b.ProofKind != nil && !slices.Contains(sealing.ProofKinds, *b.ProofKind) {
		bad = append(bad, &errcode.FieldError{Field: "proof_kind", Message: "is not a kind of proof of delivery"})
	}
	for _, in := range b.ExternalInputs {
		if !hexHash.MatchString(in.Hash) {
			bad = append(bad, &errcode.FieldError{Field: "external_inputs.hash", Message: "is not a lower-case SHA-256"})
		}
	}
	return web.Fields(bad...)
}

func (b submissionBody) body() sealing.SubmissionBody {
	out := sealing.SubmissionBody{
		Envelope: b.Envelope, GroupID: b.SubmissionGroupID, RevisesID: b.RevisesSubmissionID, PackageID: b.PackageID,
		SubmissionPackageID: b.SubmissionPackageID, AboutDocumentVersion: b.AboutDocumentID, ProofDocumentVersion: b.ProofDocumentID,
		ProofKind: b.ProofKind, ArtifactIDs: b.IncludedArtifactIDs, ExternalInputs: b.ExternalInputs, AttachmentVersions: b.AttachmentIDs,
		InvitationIDs: b.InvitationIDs, RegisterItemIDs: b.ClarificationIDs,
	}
	if b.Kind != nil {
		out.Kind = sealing.SubmissionKind(*b.Kind)
	}
	if b.Channel != nil {
		out.Channel = *b.Channel
	}
	if b.SentAt != nil {
		out.SentAt = *b.SentAt
	}
	return out
}

type keyedSubmission struct {
	key  *write.Key
	body submissionBody
}

func readSubmissionBody(c *gin.Context) (req keyedSubmission, ok bool) {
	body, err := web.ReadBody(c)
	if err == nil {
		req.key, err = web.IdempotencyKey(c, body)
	}
	if err == nil {
		err = web.DecodeJSON(body, &req.body)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return req, false
	}
	return req, true
}

func (h *submissionHandlers) record(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	req, ok := readSubmissionBody(c)
	if !ok {
		return
	}
	if err := req.body.validate(true); err != nil {
		web.AbortWithError(c, err)
		return
	}
	r, _, err := h.svc.Record(c.Request.Context(), web.Caller(c), req.key, ids[0], req.body.body())
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, submissionJSON(r))
}

func (h *submissionHandlers) correct(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "submission_id")
	if !ok {
		return
	}
	req, ok := readSubmissionBody(c)
	if !ok {
		return
	}
	if err := req.body.validate(false); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in := svcseal.CorrectionInput{SubmissionBody: req.body.body(), SameEnvelope: req.body.Envelope, SameGroup: req.body.SubmissionGroupID,
		SamePackage: req.body.PackageID}
	if req.body.Kind != nil {
		kind := sealing.SubmissionKind(*req.body.Kind)
		in.SameKind = &kind
	}
	r, _, err := h.svc.Correct(c.Request.Context(), web.Caller(c), req.key, ids[0], ids[1], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, submissionJSON(r))
}

func submissionJSON(r sealing.Submission) gin.H {
	included := r.IncludedArtifactIDs
	if included == nil {
		included = []uuid.UUID{}
	}
	return gin.H{
		"id": r.ID, "tender_id": r.TenderID, "kind": r.Kind, "channel": r.Channel, "sent_at": r.SentAt.UTC().Format(time.RFC3339Nano),
		"issued_by_user_id": r.IssuedBy, "envelope": r.Envelope, "submission_group_id": r.GroupID, "revises_submission_id": r.RevisesID,
		"corrects_submission_id": r.CorrectsID, "package_id": r.PackageID, "about_document_version_id": r.AboutDocumentVersionID,
		"proof_document_version_id": r.ProofDocumentVersionID, "proof_kind": r.ProofKind, "included_artifact_ids": included, "submission_package_id": r.SubmissionPackageID,
		"submission_package_hash": r.SubmissionPackageHash, "sealed_hash": r.SealedHash, "sealed_download_url": nil, "corrected": r.Corrected,
		"created_at": r.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}
