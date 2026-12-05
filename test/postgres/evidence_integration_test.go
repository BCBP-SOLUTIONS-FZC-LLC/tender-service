//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func gapDraft(tenant, chain uuid.UUID) evidence.Draft {
	actor := uuid.New()
	return evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: tenant, ChainKey: chain, OccurredAt: time.Now(),
		EntryType: "GapMoved", Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: actor},
		Payload: map[string]any{"gap_id": uuid.New(), "from_state": "open", "to_state": "answered", "actor_id": actor},
	}
}

func TestEvidenceTenderChainAppendsAndVerifies(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog()
	tenant, tender := uuid.New(), uuid.New()
	ctx := asTenant(tenant)

	var entries []evidence.Entry
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, insertTenderTx(ctx, tender, tenant))
		require.NoError(t, log.CreateTenderChain(ctx, tenant, tender))
		for range 3 {
			e, err := log.Append(ctx, gapDraft(tenant, tender))
			require.NoError(t, err)
			entries = append(entries, e)
		}
		return nil
	}))
	assert.Equal(t, []int64{1, 2, 3}, []int64{entries[0].Seq, entries[1].Seq, entries[2].Seq})
	assert.Equal(t, evidence.ZeroHash, entries[0].PrevHash)
	assert.Equal(t, entries[1].Hash, entries[2].PrevHash)

	// Recomputing every hash from the stored rows reproduces the chain (§3.9 Verification).
	var rows []sqlcgen.ListChainEntriesRow
	require.NoError(t, pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, dbtx pgx.Tx) error {
		var err error
		rows, err = sqlcgen.New(dbtx).ListChainEntries(ctx, sqlcgen.ListChainEntriesParams{TenantID: tenant, ChainKey: tender, AfterSeq: 0, PageSize: 10})
		return err
	}))
	require.Len(t, rows, 3)
	for i, r := range rows {
		var payload map[string]any
		require.NoError(t, json.Unmarshal(r.Payload, &payload))
		e := evidence.Entry{Draft: evidence.Draft{
			TenantID: tenant, ChainKey: tender, OccurredAt: r.OccurredAt, EntryType: r.EntryType,
			Actor: evidence.Actor{Kind: evidence.ActorKind(r.ActorKind), SubjectID: r.ActorSubjectID}, Payload: payload,
		}, Seq: r.Seq, PrevHash: r.PrevHash}
		h, err := e.ComputeHash()
		require.NoError(t, err)
		assert.Equal(t, entries[i].Hash, h, "entry %d verifies from its stored row", r.Seq)
	}
}

func TestEvidenceTenantChainStartsOnFirstAppendAndKeepsText(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog()
	tenant := uuid.New()
	ctx := asTenant(tenant)

	d := gapDraft(tenant, tenant)
	d.Text = &evidence.Text{AuthorSubjectID: d.Actor.SubjectID, SHA256: evidence.HashText("why"), Protected: "vault:v1:cipher"}
	var e evidence.Entry
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		e, err = log.Append(ctx, d)
		return err
	}))
	assert.Equal(t, int64(1), e.Seq, "the chain trigger inserted the tenant chain's head (§10.5 rule 3)")

	var sha string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT text_sha256 FROM evidence_entry_text WHERE entry_id = $1`, e.ID).Scan(&sha))
	assert.Equal(t, evidence.HashText("why"), sha)
}

// insertSealed inserts e as it is, so a test can append against a head it chose.
func insertSealed(ctx context.Context, e evidence.Entry) error {
	dbtx, _ := postgres.TxFrom(ctx)
	return sqlcgen.New(dbtx).InsertEvidenceEntry(ctx, sqlcgen.InsertEvidenceEntryParams{
		ID: e.ID, TenantID: e.TenantID, OccurredAt: e.OccurredAt, ChainKey: e.ChainKey, Seq: e.Seq,
		EntryType: e.EntryType, ActorKind: sqlcgen.ActorKindPerson, ActorSubjectID: e.Actor.SubjectID,
		Payload: []byte(`{}`), PrevHash: e.PrevHash, Hash: e.Hash,
	})
}

func chainLastSeq(t *testing.T, chain uuid.UUID) int64 {
	t.Helper()
	var last int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT last_seq FROM chain_head WHERE chain_key = $1`, chain).Scan(&last))
	return last
}

// The loser read no head, and the winner committed before the loser's insert: the loser's
// first append meets a committed head and runs once more (§10.5 rule 8).
func TestEvidenceFirstAppendAfterACommittedFirstAppendRunsAgain(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	log := pgevidence.NewLog()
	tenant := uuid.New()
	ctx := asTenant(tenant)
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		_, err := log.Append(ctx, gapDraft(tenant, tenant))
		return err
	}))

	attempts := 0
	err := tx.RunInTx(ctx, func(ctx context.Context) error {
		attempts++
		if attempts == 1 {
			e, err := evidence.Seal(gapDraft(tenant, tenant), evidence.Head{LastHash: evidence.ZeroHash})
			require.NoError(t, err)
			return insertSealed(ctx, e)
		}
		_, err := log.Append(ctx, gapDraft(tenant, tenant))
		return err
	})
	require.NoError(t, err, "the stale first append is a serialization failure, so the transaction runs again")
	assert.Equal(t, 2, attempts)
	assert.Equal(t, int64(2), chainLastSeq(t, tenant))
}

// The winner has inserted the head and not committed: the loser's insert waits on the head's
// key, then finds it taken and runs once more (§10.5 rule 8).
func TestEvidenceFirstAppendWaitingOnAnUncommittedHeadRunsAgain(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog()
	tenant := uuid.New()
	ctx := asTenant(tenant)

	appended := make(chan struct{})
	release := make(chan struct{})
	winner := make(chan error, 1)
	go func() {
		winner <- tx.RunInTx(ctx, func(ctx context.Context) error {
			if _, err := log.Append(ctx, gapDraft(tenant, tenant)); err != nil {
				return err
			}
			close(appended)
			<-release
			return nil
		})
	}()
	select {
	case <-appended:
	case err := <-winner:
		t.Fatalf("the winner ended before holding its head: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the winner did not append")
	}

	pid := make(chan int32, 1)
	attempts := 0
	loser := make(chan error, 1)
	go func() {
		loser <- tx.RunInTx(ctx, func(ctx context.Context) error {
			attempts++
			if attempts == 1 {
				dbtx, _ := postgres.TxFrom(ctx)
				var p int32
				if err := dbtx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&p); err != nil {
					return err
				}
				pid <- p
			}
			_, err := log.Append(ctx, gapDraft(tenant, tenant))
			return err
		})
	}()
	var loserPID int32
	select {
	case loserPID = <-pid:
	case <-time.After(30 * time.Second):
		t.Fatal("the loser did not start")
	}
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting bool
		err := watcher.QueryRow(context.Background(),
			`SELECT wait_event_type = 'Lock' FROM pg_stat_activity WHERE pid = $1`, loserPID).Scan(&waiting)
		return err == nil && waiting
	}, 30*time.Second, 5*time.Millisecond, "the loser waits on the winner's uncommitted head")

	close(release)
	for name, ch := range map[string]chan error{"winner": winner, "loser": loser} {
		select {
		case err := <-ch:
			require.NoError(t, err, name)
		case <-time.After(30 * time.Second):
			t.Fatalf("the %s did not finish", name)
		}
	}
	assert.Equal(t, 2, attempts, "the loser ran once more")
	assert.Equal(t, int64(2), chainLastSeq(t, tenant))
}

func TestEvidenceRefusedAppendIsAFault(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	log := pgevidence.NewLog()
	tenant := uuid.New()
	ctx := asTenant(tenant)
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		_, err := log.Append(ctx, gapDraft(tenant, tenant))
		return err
	}))

	// An entry sealed against a stale head repeats seq 1, a fork.
	err := tx.RunInTx(ctx, func(ctx context.Context) error {
		e, err := evidence.Seal(gapDraft(tenant, tenant), evidence.Head{LastSeq: 1, LastHash: evidence.ZeroHash})
		require.NoError(t, err)
		dbtx, _ := postgres.TxFrom(ctx)
		return sqlcgen.New(dbtx).InsertEvidenceEntry(ctx, sqlcgen.InsertEvidenceEntryParams{
			ID: e.ID, TenantID: tenant, OccurredAt: e.OccurredAt, ChainKey: tenant, Seq: e.Seq,
			EntryType: e.EntryType, ActorKind: sqlcgen.ActorKindPerson, ActorSubjectID: e.Actor.SubjectID,
			Payload: []byte(`{}`), PrevHash: e.PrevHash, Hash: e.Hash,
		})
	})
	require.Error(t, err, "the chain trigger refuses an entry that does not follow the head")
	assert.Equal(t, "P0001", pgcommon.SQLState(err))
}

func TestEvidenceAppendNeedsATransaction(t *testing.T) {
	_, err := pgevidence.NewLog().Append(context.Background(), gapDraft(uuid.New(), uuid.New()))
	assert.ErrorIs(t, err, postgres.ErrNoTx)
	assert.ErrorIs(t, pgevidence.NewLog().CreateTenderChain(context.Background(), uuid.New(), uuid.New()), postgres.ErrNoTx)
}

// appendKinds records the chain kind of each append.
type appendKinds struct {
	port.NopMetrics
	kinds []string
}

func (a *appendKinds) EvidenceAppend(kind string) { a.kinds = append(a.kinds, kind) }

func TestEvidenceAppendCountsItsChainKind(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	m := &appendKinds{}
	log := pgevidence.NewLog().WithMetrics(m)
	tenant, tender := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, insertTenderTx(ctx, tender, tenant))
		_, err := log.Append(ctx, gapDraft(tenant, tender))
		require.NoError(t, err)
		_, err = log.Append(ctx, gapDraft(tenant, tenant))
		return err
	}))
	assert.Equal(t, []string{"tender", "tenant"}, m.kinds, "a Tender's chain and the tenant chain are counted apart (§13.4)")
}

func TestEvidenceAppendRefusals(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	log := pgevidence.NewLog()
	tenant, other := uuid.New(), uuid.New()
	ctx := asTenant(tenant)

	err := tx.RunInTx(ctx, func(ctx context.Context) error {
		bad := gapDraft(tenant, tenant)
		bad.ID = uuid.Nil
		_, err := log.Append(ctx, bad)
		return err
	})
	assert.ErrorIs(t, err, evidence.ErrInvalidEntry, "an entry without an id is refused before it is written")

	err = tx.RunInTx(ctx, func(ctx context.Context) error {
		_, err := log.Append(ctx, gapDraft(other, other))
		return err
	})
	assert.ErrorContains(t, err, "insert evidence entry", "an entry of another tenant is refused by row-level security")
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE tenant_id = $1`, other).Scan(&rows))
	assert.Zero(t, rows)
}

func TestEvidenceStoresNeedATransactionAndNameTheFailedStatement(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	log, integrity := pgevidence.NewLog(), pgevidence.NewIntegrity(pool)
	tenant, chain := uuid.New(), uuid.New()
	now := time.Now()
	calls := map[string]func(ctx context.Context) error{
		"insert chain head": func(ctx context.Context) error { return log.CreateTenderChain(ctx, tenant, chain) },
		"lock chain head":   func(ctx context.Context) error { _, err := log.Append(ctx, gapDraft(tenant, chain)); return err },
		"read chain head":   func(ctx context.Context) error { _, _, err := integrity.ChainHead(ctx, tenant, chain); return err },
		"read chain entries": func(ctx context.Context) error {
			_, err := integrity.ChainEntries(ctx, tenant, chain, 0, 10)
			return err
		},
		"read chain heads": func(ctx context.Context) error { _, err := integrity.ChainHeads(ctx, tenant); return err },
		"record chain verification": func(ctx context.Context) error {
			return integrity.RecordVerification(ctx, port.Verification{ChainRef: port.ChainRef{TenantID: tenant, ChainKey: chain}, StartedAt: now, FinishedAt: now})
		},
		"record tenant checkpoint": func(ctx context.Context) error {
			return integrity.RecordCheckpoint(ctx, port.Checkpoint{TenantID: tenant, StartedAt: now, FinishedAt: now})
		},
		"delete old integrity checks": func(ctx context.Context) error { _, err := log.DeleteOldIntegrityChecks(ctx, 10); return err },
	}
	for label, call := range calls {
		t.Run(label, func(t *testing.T) {
			assert.ErrorIs(t, call(context.Background()), postgres.ErrNoTx, "a call outside a transaction is refused")

			var got error
			err := tx.RunInTx(asTenant(tenant), func(ctx context.Context) error {
				poisonTx(t, ctx)
				got = call(ctx)
				return errPoisoned
			})
			require.ErrorIs(t, err, errPoisoned)
			require.Error(t, got, "a failed transaction refuses the statement")
			if label != "delete old integrity checks" {
				assert.ErrorContains(t, got, label)
			}
		})
	}
}

func TestEvidenceIntegrityReadsNothingForAnUnknownChain(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	integrity := pgevidence.NewIntegrity(pool)
	tenant := uuid.New()
	require.NoError(t, tx.RunInTx(asTenant(tenant), func(ctx context.Context) error {
		head, found, err := integrity.ChainHead(ctx, tenant, uuid.New())
		require.NoError(t, err)
		assert.False(t, found, "a chain with no entries has no head")
		assert.Equal(t, evidence.Head{}, head)
		return nil
	}))
}

func TestEvidenceIntegrityAnswersADeadConnection(t *testing.T) {
	integrity := pgevidence.NewIntegrity(tenantPool(t, postgres.RoleLoop))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	after, tenant := port.ChainRef{TenantID: uuid.New(), ChainKey: uuid.New()}, uuid.New()
	checks := map[string]func() error{
		"claim changed chains":         func() error { _, err := integrity.ClaimChangedChains(ctx, time.Now(), &after, 10); return err },
		"claim all chains":             func() error { _, err := integrity.ClaimAllChains(ctx, &after, 10); return err },
		"claim checkpoint tenants":     func() error { _, err := integrity.ClaimCheckpointTenants(ctx, &tenant, 10); return err },
		"create evidence partitions":   func() error { _, err := integrity.Create(ctx, 3); return err },
		"count default partition rows": func() error { _, err := integrity.DefaultRows(ctx); return err },
	}
	for label, run := range checks {
		err := run()
		assert.ErrorIs(t, err, context.Canceled, label)
		assert.ErrorContains(t, err, label, "the failed claim is named")
	}
}

func insertTenderTx(ctx context.Context, id, tenant uuid.UUID) error {
	dbtx, _ := postgres.TxFrom(ctx)
	_, err := dbtx.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
	return err
}
