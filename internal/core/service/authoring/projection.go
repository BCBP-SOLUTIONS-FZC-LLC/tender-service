package authoring

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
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
		return a.projectRow(ctx, ref, repair, report,
			func(ctx context.Context) (bool, error) {
				live, err := a.d.Store.ContentVersionRow(ctx, ref.TenantID, want.ID)
				return err == nil && authoring.SameContent(live, want), err
			},
			func(ctx context.Context) error {
				if _, err := a.d.Store.InsertContentVersion(ctx, want); err != nil {
					return err
				}
				if a.d.Objects != nil {
					if _, err := a.d.Objects.Head(ctx, want.ObjectKey); err != nil {
						report.MissingObjects++
					}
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
		},
		func(ctx context.Context) error {
			_, err := a.d.Store.InsertOutcome(ctx, want)
			return err
		})
}

// projectRow compares one row with its entry and, in a repair pass, re-creates it when absent. A row that differs is
// counted and never changed; a re-creation the database refuses is counted as failed.
func (a *Authoring) projectRow(ctx context.Context, ref portauth.Ref, repair bool, report *ProjectionReport,
	same func(context.Context) (bool, error), insert func(context.Context) error,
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
	if err := a.d.Tx.RunInTenantTx(ctx, ref.TenantID, insert); err != nil {
		report.Failed++
		return nil //nolint:nilerr // a refused re-creation is counted and reported; the pass goes on
	}
	report.Inserted++
	return nil
}
