package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestGateRecordsATenderThatAMailOpened(t *testing.T) {
	ctx := context.Background()
	tenant, person := uuid.New(), uuid.New()
	received := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)

	for name, by := range map[string]*uuid.UUID{"by the system": nil, "by a person's decision": &person} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var created lifecycle.Tender
			f.store.EXPECT().Insert(gomock.Any(), gomock.Any(), tenant, gomock.Any(), received).DoAndReturn(
				func(_ context.Context, tid, tn uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
					created = lifecycle.Tender{ID: tid, TenantID: tn, Title: in.Title, State: lifecycle.StateReceived, ReceivedAt: at}
					return created, nil
				})
			f.log.EXPECT().CreateTenderChain(gomock.Any(), tenant, gomock.Any()).Return(nil)
			f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				assert.Equal(t, lifecycle.EntryTenderRecorded, d.EntryType)
				assert.Equal(t, "handover", d.Payload["origin"])
				if by == nil {
					assert.Equal(t, evidence.ActorSystem, d.Actor.Kind)
				} else {
					assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: person}, d.Actor)
				}
				return evidence.Entry{Draft: d, Seq: 1}, nil
			})
			f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
				require.Len(t, evs, 1)
				assert.Equal(t, lifecycle.EventReceived, evs[0].Type)
				assert.Equal(t, "handover", evs[0].Payload.(map[string]any)["origin"])
				return nil
			})

			got, seq, err := NewGate(f.svc).RecordReceived(ctx, portlc.ReceivedTender{
				TenantID: tenant, Input: lifecycle.NewTender{Title: "Bridge"}, ReceivedAt: received, Departments: []uuid.UUID{f.bd}, By: by,
			})
			require.NoError(t, err)
			assert.Equal(t, int64(1), seq)
			assert.Equal(t, created, got)
		})
	}

	t.Run("a failure of the insert, the chain, the entry or the event records nothing further", func(t *testing.T) {
		for step := range 4 {
			f := newFixture(t)
			fails := func(at int) error {
				if step == at {
					return assert.AnError
				}
				return nil
			}
			f.store.EXPECT().Insert(gomock.Any(), gomock.Any(), tenant, gomock.Any(), received).
				Return(lifecycle.Tender{ID: uuid.New(), TenantID: tenant}, fails(0))
			if step > 0 {
				f.log.EXPECT().CreateTenderChain(gomock.Any(), tenant, gomock.Any()).Return(fails(1))
			}
			if step > 1 {
				f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, fails(2))
			}
			if step > 2 {
				f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(fails(3))
			}
			_, _, err := NewGate(f.svc).RecordReceived(ctx, portlc.ReceivedTender{TenantID: tenant, ReceivedAt: received})
			require.ErrorIs(t, err, assert.AnError, "step %d", step)
		}
	})
}

func TestGateAnswersWhatAMailDecisionNeeds(t *testing.T) {
	ctx := context.Background()
	tenant, client, tender := uuid.New(), uuid.New(), uuid.New()

	f := newFixture(t)
	gate := NewGate(f.svc)

	f.store.EXPECT().Client(gomock.Any(), tenant, client).Return(portlc.Client{ID: client, Archived: true}, nil)
	_, err := gate.CheckClient(ctx, tenant, &client)
	assert.Equal(t, errcode.ClientArchived, codeOf(t, err))

	assert.Equal(t, []uuid.UUID{f.bd}, gate.TenderBDDepartments(ctx, tenant))

	f.store.EXPECT().Get(gomock.Any(), tenant, tender).Return(lifecycle.Tender{ID: tender, Title: "Bridge"}, nil)
	got, err := gate.Tender(ctx, tenant, tender)
	require.NoError(t, err)
	assert.Equal(t, "Bridge", got.Title)
}
