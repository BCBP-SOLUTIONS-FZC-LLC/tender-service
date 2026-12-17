package authoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	domauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestAssignRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodPatch, d, true, false),
		[]refusal{
			invalid("an edit with no record version", http.MethodPatch, d, "", `{"due_at":null}`, "record_version"),
			invalid("an edit with a null record version", http.MethodPatch, d, "", `{"due_at":null,"record_version":null}`, "record_version"),
			invalid("an edit that names no field", http.MethodPatch, d, "", `{"record_version":1}`, "owner_user_id"),
			invalid("an owner that is no id", http.MethodPatch, d, "", `{"owner_user_id":"x","record_version":1}`, "owner_user_id"),
			invalid("a due date with no time", http.MethodPatch, d, "", `{"due_at":"2026-07-01","record_version":1}`, "due_at"),
		},
	))
}

func TestDecodeAssignmentTellsAnAbsentFieldFromANullOne(t *testing.T) {
	owner := uuid.New()
	a, err := decodeAssignment([]byte(`{"owner_user_id":"` + owner.String() + `","record_version":4}`))
	require.NoError(t, err)
	assert.Equal(t, domauth.Assignment{Owner: domauth.OptionalID{Set: true, Value: &owner}, RecordVersion: 4}, a)

	a, err = decodeAssignment([]byte(`{"owner_user_id":null,"due_at":"2026-07-01T14:00:00+04:00","record_version":4}`))
	require.NoError(t, err)
	assert.Equal(t, domauth.OptionalID{Set: true}, a.Owner)
	require.NotNil(t, a.Due.Value)
	assert.True(t, a.Due.Value.Equal(time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)))
}

func TestAssignRouteAnswersTheDeliverable(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenders, reads, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockStore(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) })
	tenant, owner := uuid.New(), uuid.New()
	tender := lifecycle.Tender{ID: uuid.New(), TenantID: tenant, State: lifecycle.StateActive}
	due := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	d := domauth.Deliverable{ID: uuid.New(), TenantID: tenant, TenderID: tender.ID, State: domauth.DeliverableInReview, OwnerUserID: &owner, DueAt: &due, RecordVersion: 2}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender.ID, access.LevelEdit, true).Return(tender, nil)
	reads.EXPECT().Deliverable(gomock.Any(), tenant, tender.ID, d.ID).Return(d, nil)
	tenders.EXPECT().Lock(gomock.Any(), tenant, tender.ID).Return(tender, nil)
	store.EXPECT().LockDeliverable(gomock.Any(), tenant, tender.ID, d.ID).Return(d, nil)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svcauth.New(svcauth.Deps{
			Tx: tx, Store: store, Reads: reads, Tenders: tenders, Writes: write.NewRunner(tx, mocks.NewMockIdempotencyStore(ctrl)),
		})}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/tenders/"+tender.ID.String()+"/deliverables/"+d.ID.String(),
		strings.NewReader(`{"owner_user_id":"`+owner.String()+`","record_version":2}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, owner.String(), body["owner_user_id"])
	assert.Equal(t, "2001-01-01T00:00:00Z", body["due_at"])
	assert.Equal(t, true, body["overdue"])
	assert.NotContains(t, body, "section_counts", "the answer counts no Sections")
	assert.NotContains(t, body, "artifact_voided")
}
