package authoring

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

const projectionPage = 500

// ProjectionReport counts what one projection pass found.
type ProjectionReport struct {
	Chains int
	// Inserted are rows re-created from their entries; Absent are rows a compare-only pass found missing.
	Inserted       int
	Absent         int
	Differing      int
	MissingObjects int
	Failed         int
}

// ProjectionPass reads the ContentSubmitted and ReviewRecorded entries of the Tender chains changed since since, or of
// every chain when since is nil, and compares each with its row. With repair it re-creates an absent row from its
// entry, content versions before review outcomes, and checks a re-created version's object; it never updates or
// deletes a row. Without repair it writes nothing, which is the projection rebuild exercise (§7.3.26 items 1, 2
// and 9).
func (a *Authoring) ProjectionPass(ctx context.Context, since *time.Time, batch int, repair bool) (ProjectionReport, error) {
	var report ProjectionReport
	var after *portauth.Ref
	for {
		chains, err := a.d.Store.ClaimProjectionChains(ctx, since, after, batch)
		if err != nil {
			return report, err
		}
		for _, ref := range chains {
			if err := a.projectChain(ctx, ref, repair, &report); err != nil {
				return report, err
			}
			report.Chains++
		}
		if len(chains) < batch {
			return report, nil
		}
		after = &chains[len(chains)-1]
	}
}

func (a *Authoring) chainEntries(ctx context.Context, ref portauth.Ref) ([]authoring.LogEntry, error) {
	var all []authoring.LogEntry
	var seq int64
	for {
		var page []authoring.LogEntry
		err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
			var err error
			page, err = a.d.Store.ProjectionEntries(ctx, ref.TenantID, ref.ID, seq, projectionPage)
			return err
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < projectionPage {
			return all, nil
		}
		seq = page[len(page)-1].Seq
	}
}

func (a *Authoring) projectChain(ctx context.Context, ref portauth.Ref, repair bool, report *ProjectionReport) error {
	entries, err := a.chainEntries(ctx, ref)
	if err != nil {
		return err
	}
	for _, kind := range []string{authoring.EntryContentSubmitted, authoring.EntryReviewRecorded} {
		for _, e := range entries {
			if e.Type != kind {
				continue
			}
			if err := a.projectEntry(ctx, ref, e, repair, report); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *Authoring) projectEntry(ctx context.Context, ref portauth.Ref, e authoring.LogEntry, repair bool, report *ProjectionReport) error {
	if e.Type == authoring.EntryContentSubmitted {
		want, err := authoring.ContentOf(e.Payload)
		if err != nil {
			report.Failed++
			return nil //nolint:nilerr // an unreadable entry is counted and reported; the pass goes on
		}
		missing := false
		return a.projectRow(ctx, ref, repair, report,
			func(ctx context.Context) (bool, error) {
				live, err := a.d.Store.ContentVersionRow(ctx, ref.TenantID, want.ID)
				return err == nil && authoring.SameContent(live, want), err
			},
			func(ctx context.Context) (err error) {
				want, missing, err = a.restoredObject(ctx, want)
				return err
			},
			func(ctx context.Context) error {
				if _, err := a.d.Store.InsertContentVersion(ctx, want); err != nil {
					return err
				}
				if missing {
					report.MissingObjects++
				}
				return nil
			})
	}
	want, err := authoring.OutcomeOf(e.Payload)
	if err != nil {
		report.Failed++
		return nil //nolint:nilerr // an unreadable entry is counted and reported; the pass goes on
	}
	return a.projectRow(ctx, ref, repair, report,
		func(ctx context.Context) (bool, error) {
			live, err := a.d.Store.OutcomeRow(ctx, ref.TenantID, want.ID)
			return err == nil && authoring.SameOutcome(live, want), err
		}, nil,
		func(ctx context.Context) error {
			_, err := a.d.Store.InsertOutcome(ctx, want)
			return err
		})
}

// restoredObject gives a re-created file version the scan state its object proves: only a clean file reaches the final
// key encrypted, so anything else leaves the version pending (§7.3.26 item 2). It reports an object that is missing.
func (a *Authoring) restoredObject(ctx context.Context, v authoring.ContentVersion) (authoring.ContentVersion, bool, error) {
	if a.d.Objects == nil {
		return v, false, nil
	}
	info, err := a.d.Objects.Head(ctx, v.ObjectKey)
	switch {
	case errors.Is(err, port.ErrObjectMissing):
		return v, true, nil
	case err != nil:
		return v, false, err
	}
	meta := info.Metadata
	wrapped := meta["wrapped-data-key"]
	// A value that does not parse is the zero value, and leaves the version pending.
	keyVersion, _ := strconv.Atoi(meta["data-key-version"])
	bound, _ := uuid.Parse(meta["bound-version-id"])
	if !v.IsFile() || wrapped == "" || info.VersionID == "" || keyVersion == 0 || bound == uuid.Nil || meta["content-sha256"] != v.ContentHash {
		return v, false, nil
	}
	at := v.CreatedAt
	v.ScanState, v.ScanClearedAt, v.ScanCompletedAt, v.EncryptedAt = authoring.ScanClean, &at, &at, &at
	v.WrappedDataKey, v.DataKeyVersion, v.BoundVersionID, v.ObjectVersionID = &wrapped, &keyVersion, &bound, &info.VersionID
	return v, false, nil
}

// projectRow compares one row with its entry and, in a repair pass, re-creates it when absent. A row that differs is
// counted and never changed; a re-creation that is refused is counted as failed. prepare, when set, runs before the
// transaction of the insert.
func (a *Authoring) projectRow(ctx context.Context, ref portauth.Ref, repair bool, report *ProjectionReport,
	same func(context.Context) (bool, error), prepare, insert func(context.Context) error,
) error {
	var matches bool
	err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		matches, err = same(ctx)
		return err
	})
	switch {
	case err == nil && matches:
		return nil
	case err == nil:
		report.Differing++
		return nil
	case !errors.Is(err, authoring.ErrNotFound):
		return err
	case !repair:
		report.Absent++
		return nil
	}
	if prepare != nil {
		if err := prepare(ctx); err != nil {
			report.Failed++
			return nil //nolint:nilerr // counted and reported; a later pass tries again
		}
	}
	if err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, insert); err != nil {
		report.Failed++
		return nil //nolint:nilerr // a refused re-creation is counted and reported; the pass goes on
	}
	report.Inserted++
	return nil
}
