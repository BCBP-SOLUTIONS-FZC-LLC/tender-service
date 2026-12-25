package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var (
	_ portlc.RetentionStore    = (*Store)(nil)
	_ portlc.PurgeBacklogStore = (*Store)(nil)
)

type purgeStep struct {
	table string
	run   func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error)
}

// purgeSteps delete a Tender's rows, children first (LLD §19.2 step 5). The foreign keys that form cycles are
// deferred to the commit, and every other key is restrict, so a table comes after every table that names it. The
// outcome record stays for the client history and the reporting export, until the tenant departs (§2.18.7).
var purgeSteps = []purgeStep{
	{"compliance_item", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeComplianceItemRows(ctx, sqlcgen.PurgeComplianceItemRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"post_bid_item", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgePostBidItemRows(ctx, sqlcgen.PurgePostBidItemRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"bid_cost_item", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeBidCostItemRows(ctx, sqlcgen.PurgeBidCostItemRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"pricing_handoff", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgePricingHandoffRows(ctx, sqlcgen.PurgePricingHandoffRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"security_record", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeSecurityRecordRows(ctx, sqlcgen.PurgeSecurityRecordRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"decision_approval", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeDecisionApprovalRows(ctx, sqlcgen.PurgeDecisionApprovalRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"decision_record", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeDecisionRecordRows(ctx, sqlcgen.PurgeDecisionRecordRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"invitation", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeInvitationRows(ctx, sqlcgen.PurgeInvitationRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"gap", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeGapRows(ctx, sqlcgen.PurgeGapRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"comment", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeCommentRows(ctx, sqlcgen.PurgeCommentRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"review_outcome", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeReviewOutcomeRows(ctx, sqlcgen.PurgeReviewOutcomeRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"generation_citation", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeGenerationCitationRows(ctx, sqlcgen.PurgeGenerationCitationRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"section_draft", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeSectionDraftRows(ctx, sqlcgen.PurgeSectionDraftRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"content_version", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeContentVersionRows(ctx, sqlcgen.PurgeContentVersionRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"automation_run", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeAutomationRunRows(ctx, sqlcgen.PurgeAutomationRunRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"participation_question", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeParticipationQuestionRows(ctx, sqlcgen.PurgeParticipationQuestionRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"artifact", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeArtifactRows(ctx, sqlcgen.PurgeArtifactRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"counterparty_response", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeCounterpartyResponseRows(ctx, sqlcgen.PurgeCounterpartyResponseRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"clarification_item", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeClarificationItemRows(ctx, sqlcgen.PurgeClarificationItemRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"submission_record", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeSubmissionRecordRows(ctx, sqlcgen.PurgeSubmissionRecordRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"submission_package", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeSubmissionPackageRows(ctx, sqlcgen.PurgeSubmissionPackageRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"risk_profile", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeRiskProfileRows(ctx, sqlcgen.PurgeRiskProfileRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"kti_version", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeKtiVersionRows(ctx, sqlcgen.PurgeKtiVersionRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"section", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeSectionRows(ctx, sqlcgen.PurgeSectionRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"deliverable", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeDeliverableRows(ctx, sqlcgen.PurgeDeliverableRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"document_version", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeDocumentVersionRows(ctx, sqlcgen.PurgeDocumentVersionRowsParams{TenantID: tenant, TenderID: pg.UUID(&tender)})
	}},
	{"stage", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeStageRows(ctx, sqlcgen.PurgeStageRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"package", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgePackageRows(ctx, sqlcgen.PurgePackageRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"handover_file_link", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeHandoverFileLinkRows(ctx, sqlcgen.PurgeHandoverFileLinkRowsParams{TenantID: tenant, TenderID: pg.UUID(&tender)})
	}},
	{"handover", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeHandoverRows(ctx, sqlcgen.PurgeHandoverRowsParams{TenantID: tenant, TenderID: pg.UUID(&tender)})
	}},
	{"terminal_failure", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeTerminalFailureRows(ctx, sqlcgen.PurgeTerminalFailureRowsParams{TenantID: tenant, TenderID: pg.UUID(&tender)})
	}},
	{"evidence_entry_text", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeEvidenceEntryTextRows(ctx, sqlcgen.PurgeEvidenceEntryTextRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"evidence_log", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeEvidenceLogRows(ctx, sqlcgen.PurgeEvidenceLogRowsParams{TenantID: tenant, TenderID: tender})
	}},
	{"integrity_check", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeIntegrityCheckRows(ctx, sqlcgen.PurgeIntegrityCheckRowsParams{TenantID: tenant, TenderID: pg.UUID(&tender)})
	}},
	{"chain_head", func(ctx context.Context, q *sqlcgen.Queries, tenant, tender uuid.UUID) (int64, error) {
		return q.PurgeChainHeadRows(ctx, sqlcgen.PurgeChainHeadRowsParams{TenantID: tenant, TenderID: tender})
	}},
}

// PurgeTables names the tables of purgeSteps in their delete order, and the Tender's own row last.
func PurgeTables() []string {
	out := make([]string, 0, len(purgeSteps)+1)
	for _, s := range purgeSteps {
		out = append(out, s.table)
	}
	return append(out, "tender")
}

func (s *Store) DueForPurge(ctx context.Context, limit int) ([]portlc.PurgeDue, error) {
	var rows []sqlcgen.DueTendersForPurgeRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.DueTendersForPurge(ctx, int32(limit)) //nolint:gosec // a configured batch size
		return e
	})
	out := make([]portlc.PurgeDue, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.PurgeDue{TenantID: r.TenantID, TenderID: r.TenderID})
	}
	return out, err
}

func (s *Store) OldestPurgeDueAge(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		seconds, e = q.OldestPurgeDueAge(ctx)
		return e
	})
	return time.Duration(seconds * float64(time.Second)), err
}

func (s *Store) ObjectsOf(ctx context.Context, tenantID, tenderID uuid.UUID) (portlc.PurgeObjects, error) {
	var out portlc.PurgeObjects
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out.Documents, e = q.PurgeDocumentObjectKeys(ctx, sqlcgen.PurgeDocumentObjectKeysParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)})
		if e != nil {
			return e
		}
		out.Sealed, e = q.PurgeSealedObjectKeys(ctx, sqlcgen.PurgeSealedObjectKeysParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return out, err
}

func (s *Store) PurgeStillDue(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	due := false
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		due, e = q.IsTenderDueForPurge(ctx, sqlcgen.IsTenderDueForPurgeParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return due, err
}

func (s *Store) Purge(ctx context.Context, tenantID, tenderID uuid.UUID) (map[string]int64, bool, error) {
	counts := map[string]int64{}
	found := true
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.LockDueTenderForPurge(ctx, sqlcgen.LockDueTenderForPurgeParams{TenantID: tenantID, TenderID: tenderID}); err != nil {
			if errors.Is(err, pgcommon.ErrNoRows) {
				found = false
				return nil
			}
			return fmt.Errorf("lock tender: %w", err)
		}
		return purgeRows(ctx, q, tenantID, tenderID, counts)
	})
	return counts, found, err
}

// purgeRows deletes a locked Tender's rows, children first, and counts them (§19.2 step 5, §19.6 destruction step 6).
func purgeRows(ctx context.Context, q *sqlcgen.Queries, tenantID, tenderID uuid.UUID, counts map[string]int64) error {
	for _, step := range purgeSteps {
		n, err := step.run(ctx, q, tenantID, tenderID)
		if err != nil {
			return fmt.Errorf("purge %s: %w", step.table, err)
		}
		if n > 0 {
			counts[step.table] = n
		}
	}
	if err := q.ClearReissuedTender(ctx, sqlcgen.ClearReissuedTenderParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)}); err != nil {
		return fmt.Errorf("clear reissue references: %w", err)
	}
	if err := q.ClearPurgedMatches(ctx, sqlcgen.ClearPurgedMatchesParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)}); err != nil {
		return fmt.Errorf("clear mail suggestions: %w", err)
	}
	n, err := q.PurgeTenderRow(ctx, sqlcgen.PurgeTenderRowParams{TenantID: tenantID, TenderID: tenderID})
	if err != nil {
		return fmt.Errorf("purge tender: %w", err)
	}
	counts["tender"] = n
	return nil
}
