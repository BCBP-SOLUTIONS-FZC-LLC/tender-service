package documents

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var errKeyClash = errors.New("key information version changed")

// Keys reads Key Tender Information and applies a person's verifications and returnable marks (§7.2.15 to §7.2.17).
type Keys struct {
	tx       port.Transactor
	tenders  portlc.TenderAccess
	dates    portlc.KeyDates
	store    portdoc.KeyStore
	profiles port.ProfileSource
	crypto   port.Encrypter
	evidence port.EvidenceLog
	risk     port.RiskRecompute
	log      port.Logger
	now      func() time.Time
}

func NewKeys(tx port.Transactor, tenders portlc.TenderAccess, dates portlc.KeyDates, store portdoc.KeyStore,
	profiles port.ProfileSource, crypto port.Encrypter, log port.EvidenceLog,
) *Keys {
	return &Keys{tx: tx, tenders: tenders, dates: dates, store: store, profiles: profiles, crypto: crypto, evidence: log, now: time.Now}
}

// WithRisk makes a change of a risk-bearing field ask for a new Risk Profile version once its transaction has
// committed (§7.4.20 step 12). Without it a change computes none and the risk reconciler picks the Tender up.
func (k *Keys) WithRisk(r port.RiskRecompute, log port.Logger) *Keys {
	k.risk, k.log = r, log
	return k
}

type KeyQuery struct {
	VersionNo *int
	Group     string
	FieldKeys []string
	Compare   bool
}

type KeyView struct {
	Version documents.KeyVersion
	Info    documents.KeyInformation
	Latest  bool
	Changed []string
}

func (k *Keys) Get(ctx context.Context, id identity.Identity, tenderID uuid.UUID, q KeyQuery) (KeyView, error) {
	if _, err := k.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return KeyView{}, err
	}
	latest, err := k.store.LatestKey(ctx, id.TenantID, tenderID)
	if err != nil {
		return KeyView{}, keyMissing(err)
	}
	v := latest
	if q.VersionNo != nil && *q.VersionNo != latest.VersionNo {
		if v, err = k.store.KeyByNumber(ctx, id.TenantID, tenderID, *q.VersionNo); err != nil {
			return KeyView{}, keyMissing(err)
		}
	}
	info, err := k.open(ctx, v)
	if err != nil {
		return KeyView{}, err
	}
	out := KeyView{Version: v, Latest: v.VersionNo == latest.VersionNo}
	if q.Compare {
		var prev documents.KeyInformation
		if v.VersionNo > 1 {
			p, err := k.store.KeyByNumber(ctx, id.TenantID, tenderID, v.VersionNo-1)
			if err != nil {
				return KeyView{}, err
			}
			if prev, err = k.open(ctx, p); err != nil {
				return KeyView{}, err
			}
		}
		out.Changed = documents.ChangedKeys(prev, info)
	}
	info.Fields = slices.DeleteFunc(info.Fields, func(f documents.KeyField) bool {
		return (q.Group != "" && f.Group != q.Group) || (len(q.FieldKeys) > 0 && !slices.Contains(q.FieldKeys, f.Key))
	})
	out.Info = info
	return out, nil
}

func (k *Keys) Versions(ctx context.Context, id identity.Identity, tenderID uuid.UUID, before *int, limit int) ([]documents.KeyVersion, error) {
	if _, err := k.tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, err
	}
	return k.store.KeyVersions(ctx, id.TenantID, tenderID, before, limit)
}

// Returnables lists the returnables of the latest version that are found or not applicable, computed on read, then the
// `addendum_acknowledged` returnable of each live addendum version (§7.2.17 step 5, §2.8.1). A Tender with no version
// and no addendum has none.
func (k *Keys) Returnables(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (documents.KeyVersion, []documents.KeyField, error) {
	view, err := k.Get(ctx, id, tenderID, KeyQuery{Group: documents.ReturnablesGroup})
	missing := false
	if e, ok := errcode.As(err); ok && e.Code == errcode.KeyInformationNotFound {
		missing, err = true, nil
	}
	if err != nil {
		return documents.KeyVersion{}, nil, err
	}
	acks, err := k.store.AddendumAcks(ctx, id.TenantID, tenderID)
	if err != nil {
		return documents.KeyVersion{}, nil, err
	}
	if missing && len(acks) == 0 {
		return documents.KeyVersion{}, nil, errcode.New(errcode.KeyInformationNotFound, "")
	}
	items := slices.DeleteFunc(view.Info.Fields, func(f documents.KeyField) bool { return f.Outcome == documents.OutcomeNoSupport })
	for _, a := range acks {
		items = append(items, a.Field())
	}
	return view.Version, items, nil
}

type KeyChange struct {
	VersionNo int
	Revision  int
	Change    documents.FieldChange
	Note      *string
}

// Change applies a person's verification or correction of one field (§7.2.16).
func (k *Keys) Change(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey string, c KeyChange) (documents.KeyField, error) {
	t, err := k.tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return documents.KeyField{}, err
	}
	mutate, after := k.change(ctx, id, t, fieldKey, c)
	var risky, assessing bool
	inner := mutate
	mutate = func(v documents.KeyVersion, f *documents.KeyField) error {
		if err := inner(v, f); err != nil || k.risk == nil {
			return err
		}
		prof, err := k.profiles.Pinned(ctx, id.TenantID, v.ProfileVersion)
		risky = err == nil && prof.CarriesRisk(fieldKey)
		return nil
	}
	next := after
	after = func(ctx context.Context, t lifecycle.Tender, v documents.KeyVersion, f documents.KeyField) error {
		assessing = t.State == lifecycle.StateAssessing
		return next(ctx, t, v, f)
	}
	field, err := k.write(ctx, id, tenderID, fieldKey, c.VersionNo, c.Revision, errcode.KeyFieldNotFound, mutate, after)
	if err == nil && risky && assessing {
		k.recompute(ctx, id.TenantID, tenderID)
	}
	return field, err
}

// recompute asks for a new Risk Profile version after the change committed; a failure leaves the Tender to the risk
// reconciler (§7.4.20 step 13).
func (k *Keys) recompute(ctx context.Context, tenantID, tenderID uuid.UUID) {
	if err := k.risk.Recompute(ctx, tenantID, tenderID); err != nil && k.log != nil {
		k.log.Warn("risk profile recompute after a key information change failed", map[string]any{"tender_id": tenderID, "error": err.Error()})
	}
}

// Supply prepares a value a person supplied for a field with no supporting evidence, provenanced to the person.
// The returned apply runs in the caller's transaction: it locks the Tender and writes the latest version where its
// record version still matches (§7.3.20 step 6).
func (k *Keys) Supply(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey, value string) (func(context.Context) error, error) {
	t, err := k.tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return nil, err
	}
	mutate, after := k.change(ctx, id, t, fieldKey, KeyChange{
		Change: documents.FieldChange{Kind: documents.ChangeSupply, Interpretation: map[string]any{"value": value}},
	})
	w, err := k.prepare(ctx, id, tenderID, fieldKey, nil, nil, errcode.KeyFieldNotFound, mutate)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		err := k.commit(ctx, id, tenderID, w, after)
		if errors.Is(err, errKeyClash) {
			return errcode.New(errcode.OptimisticLockConflict, "")
		}
		return err
	}, nil
}

// change is the field move and the entry of a person's change (§7.2.16 steps 4 and 8).
func (k *Keys) change(ctx context.Context, id identity.Identity, t lifecycle.Tender, fieldKey string, c KeyChange) (
	func(documents.KeyVersion, *documents.KeyField) error,
	func(context.Context, lifecycle.Tender, documents.KeyVersion, documents.KeyField) error,
) {
	var dateKind string
	var dateAt time.Time
	var holders []uuid.UUID
	if c.Change.Kind != documents.ChangeConfirm && c.Change.Kind != documents.ChangeDispute && c.Change.Interpretation != nil {
		holders = k.tenders.Holders(ctx, t, id.UserID)
	}
	mutate := func(v documents.KeyVersion, f *documents.KeyField) error {
		if err := f.Apply(c.Change, id.UserID, k.now()); err != nil {
			return err
		}
		if c.Change.Kind == documents.ChangeConfirm || c.Change.Kind == documents.ChangeDispute || c.Change.Interpretation == nil {
			return nil
		}
		prof, err := k.profiles.Pinned(ctx, id.TenantID, v.ProfileVersion)
		if err != nil {
			return err
		}
		for kind, key := range prof.DateFields() {
			if key == fieldKey && kind != "submission_envelopes" {
				dateKind = kind
				dateAt, err = documents.KeyDate(kind, f.Interpretation, t.SubmissionDeadline)
				return err
			}
		}
		return nil
	}
	after := func(ctx context.Context, t lifecycle.Tender, v documents.KeyVersion, f documents.KeyField) error {
		entryID := uuid.Must(uuid.NewV7())
		var text *evidence.Text
		facts := documents.VerifiedFacts(fieldKey, v.VersionNo, c.Change.Kind)
		if c.Note != nil {
			var err error
			if text, err = write.EntryText(ctx, k.crypto, id, entryID, map[string]string{"note": *c.Note}); err != nil {
				return err
			}
			facts["text_sha256"] = text.SHA256
		}
		entry, err := k.evidence.Append(ctx, evidence.Draft{
			ID: entryID, TenantID: id.TenantID, ChainKey: t.ID, OccurredAt: k.now(), EntryType: documents.EntryKeyVerified,
			Actor: person(id), Payload: facts, TraceID: id.RequestID, Text: text,
		})
		if err != nil || dateKind == "" {
			return err
		}
		return k.dates.Correct(ctx, t, dateKind, dateAt, entry.Seq, holders)
	}
	return mutate, after
}

// Mark sets, changes or withdraws a returnable's mark (§7.2.17).
func (k *Keys) Mark(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey string, versionNo, revision int, status string) (documents.KeyField, error) {
	if err := k.tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
		return documents.KeyField{}, err
	}
	if _, err := k.tenders.Load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return documents.KeyField{}, err
	}
	if versionID, ok := documents.ParseAddendumKey(fieldKey); ok {
		return k.markAddendum(ctx, id, tenderID, versionID, revision, status)
	}
	mutate := func(_ documents.KeyVersion, f *documents.KeyField) error { return f.Mark(status, id.UserID, k.now()) }
	after := func(ctx context.Context, t lifecycle.Tender, v documents.KeyVersion, _ documents.KeyField) error {
		_, err := k.evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: id.TenantID, ChainKey: t.ID, OccurredAt: k.now(), EntryType: documents.EntryReturnableMark,
			Actor: person(id), Payload: documents.MarkedFacts(fieldKey, v.VersionNo, status), TraceID: id.RequestID,
		})
		return err
	}
	return k.write(ctx, id, tenderID, fieldKey, versionNo, revision, errcode.ReturnableNotFound, mutate, after)
}

// markAddendum sets, changes or withdraws the mark of an addendum version's `addendum_acknowledged` returnable. The
// revision it states is the record version of the version row, and no Key Tender Information version is read (§2.8.1).
func (k *Keys) markAddendum(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID, revision int, status string) (documents.KeyField, error) {
	var field documents.KeyField
	err := k.tx.RunInTx(ctx, func(ctx context.Context) error {
		t, err := k.tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		ack, err := k.store.AddendumAckForUpdate(ctx, id.TenantID, tenderID, versionID)
		if errors.Is(err, documents.ErrNotFound) {
			return errcode.New(errcode.ReturnableNotFound, "")
		}
		if err != nil {
			return err
		}
		if int64(revision) != ack.Revision {
			return errcode.New(errcode.KeyFieldRevisionConflict, "").With("current_field_revision", ack.Revision)
		}
		field = ack.Field()
		at := k.now()
		if err := field.Mark(status, id.UserID, at); err != nil {
			return err
		}
		if t.State.Closed() {
			return errcode.New(errcode.TenderClosed, "")
		}
		next, err := k.store.SetAddendumMark(ctx, id.TenantID, versionID, field.ReturnableMark, id.UserID, at)
		if err != nil {
			return err
		}
		field.Revision = int(next) //nolint:gosec // a record version stays far below the int range
		_, err = k.evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: at, EntryType: documents.EntryReturnableMark,
			Actor: person(id), Payload: documents.AddendumMarkedFacts(versionID, status), TraceID: id.RequestID,
		})
		return err
	})
	return field, err
}

// keyWrite is one field change read, applied and encrypted before its transaction.
type keyWrite struct {
	version   documents.KeyVersion
	field     *documents.KeyField
	protected string
}

// write changes one field of the latest version: read and decrypt, check the version and the field
// revision, apply, encrypt, then write matching the record version under the Tender lock. A clash on the
// record version reads again once (§7.2.16 steps 2 to 7).
func (k *Keys) write(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey string, versionNo, revision int,
	missing errcode.Code,
	mutate func(documents.KeyVersion, *documents.KeyField) error,
	after func(context.Context, lifecycle.Tender, documents.KeyVersion, documents.KeyField) error,
) (documents.KeyField, error) {
	for range 2 {
		w, err := k.prepare(ctx, id, tenderID, fieldKey, &versionNo, &revision, missing, mutate)
		if err != nil {
			return documents.KeyField{}, err
		}
		err = k.tx.RunInTx(ctx, func(ctx context.Context) error { return k.commit(ctx, id, tenderID, w, after) })
		if errors.Is(err, errKeyClash) {
			continue
		}
		return *w.field, err
	}
	return documents.KeyField{}, errcode.New(errcode.OptimisticLockConflict, "")
}

// prepare reads the latest version and applies the change. A nil version or revision takes the current one.
func (k *Keys) prepare(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey string, versionNo, revision *int,
	missing errcode.Code, mutate func(documents.KeyVersion, *documents.KeyField) error,
) (keyWrite, error) {
	v, err := k.store.LatestKey(ctx, id.TenantID, tenderID)
	if err != nil {
		return keyWrite{}, keyMissing(err)
	}
	if versionNo != nil && v.VersionNo != *versionNo {
		return keyWrite{}, errcode.New(errcode.KeyVersionSuperseded, "").With("current_version_no", v.VersionNo)
	}
	info, err := k.open(ctx, v)
	if err != nil {
		return keyWrite{}, err
	}
	f, ok := info.Field(fieldKey)
	if !ok {
		return keyWrite{}, errcode.New(missing, "")
	}
	if revision != nil && f.Revision != *revision {
		return keyWrite{}, errcode.New(errcode.KeyFieldRevisionConflict, "").With("current_field_revision", f.Revision)
	}
	if err := mutate(v, f); err != nil {
		return keyWrite{}, err
	}
	protected, err := k.seal(ctx, v, info)
	if err != nil {
		return keyWrite{}, err
	}
	return keyWrite{version: v, field: f, protected: protected}, nil
}

// commit writes a prepared change inside the caller's transaction under the Tender lock.
func (k *Keys) commit(ctx context.Context, id identity.Identity, tenderID uuid.UUID, w keyWrite,
	after func(context.Context, lifecycle.Tender, documents.KeyVersion, documents.KeyField) error,
) error {
	t, err := k.tenders.Lock(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	// An extraction that finished since the read inserted a newer version, under the same lock.
	latest, err := k.store.LatestKey(ctx, id.TenantID, tenderID)
	if err != nil {
		return err
	}
	if latest.ID != w.version.ID {
		return errcode.New(errcode.KeyVersionSuperseded, "").With("current_version_no", latest.VersionNo)
	}
	written, err := k.store.WriteKey(ctx, id.TenantID, w.version.ID, w.version.RecordVersion, w.protected)
	if errors.Is(err, documents.ErrNotFound) {
		return errKeyClash
	}
	if err != nil {
		return err
	}
	return after(ctx, t, written, *w.field)
}

// Present names the key-information gaps whose field the latest Key Tender Information version now supports, for the
// Authoring module's re-evaluation; a Tender with no version supports none (§7.3.20 step 11).
func (k *Keys) Present(ctx context.Context, tenantID, tenderID uuid.UUID, gaps []authoring.Gap) ([]uuid.UUID, error) {
	var wanted []authoring.Gap
	for _, g := range gaps {
		if g.Source == authoring.GapKeyInformationField && g.SubjectKey != nil {
			wanted = append(wanted, g)
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	v, err := k.store.LatestKey(ctx, tenantID, tenderID)
	if errors.Is(err, documents.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := k.open(ctx, v)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, g := range wanted {
		if f, ok := info.Field(*g.SubjectKey); ok && f.Outcome != documents.OutcomeNoSupport {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

func (k *Keys) open(ctx context.Context, v documents.KeyVersion) (documents.KeyInformation, error) {
	plain, err := k.crypto.Decrypt(ctx, v.TenantID, []port.Protected{{Table: documents.KeyTable, RowID: v.ID, Ciphertext: v.Protected}})
	if err != nil {
		return documents.KeyInformation{}, err
	}
	return documents.ParseKeyInformation(plain[0])
}

func (k *Keys) seal(ctx context.Context, v documents.KeyVersion, info documents.KeyInformation) (string, error) {
	b, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	return k.crypto.Encrypt(ctx, v.TenantID, documents.KeyTable, v.ID, b)
}

func keyMissing(err error) error {
	if errors.Is(err, documents.ErrNotFound) {
		return errcode.New(errcode.KeyInformationNotFound, "")
	}
	return err
}
