package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultPartner = "partner"
	// partnerAttempts is how many times a write reads the list again after another write changed it.
	partnerAttempts = 3
)

var errPartnerListChanged = errors.New("the partner list changed since it was read")

type PartnerDeps struct {
	Tx       port.Transactor
	Store    portcomm.PartnerStore
	Tenders  portlc.TenderAccess
	Crypto   port.Encrypter
	Evidence port.EvidenceLog
	Writes   *write.Runner
}

// Partners maintains the joint-venture partner list of a Tender (§7.6.11).
type Partners struct {
	d     PartnerDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewPartners(d PartnerDeps) *Partners {
	return &Partners{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// PartnerList is the partner entries with the company's remaining share.
type PartnerList struct {
	Partners     []commercial.Partner
	CompanyShare json.Number
}

// NewPartner is a creation request (§5.2.6.5.2).
type NewPartner struct {
	Organisation  string
	SharePct      json.Number
	Lead          bool
	ContactName   *string
	Contributions []commercial.Contribution
}

// List reads every entry, removed ones included (§5.2.6.5.1).
func (s *Partners) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (PartnerList, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return PartnerList{}, err
	}
	o, err := s.open(ctx, id.TenantID, tenderID)
	if err != nil {
		return PartnerList{}, err
	}
	return PartnerList{Partners: o.list, CompanyShare: o.list.CompanyShare()}, nil
}

// Add records a partner. A repeated key answers the first partner before any check (§10.3 rule 4).
func (s *Partners) Add(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewPartner) (commercial.Partner, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.Partner{}, false, err
		}
		got, err := s.read(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Partner{}, false, err
	}
	if err := s.checkContributions(ctx, id.TenantID, tenderID, in.Contributions); err != nil {
		return commercial.Partner{}, false, err
	}
	p := commercial.Partner{
		ID: s.newID(), Organisation: in.Organisation, SharePct: in.SharePct, Lead: in.Lead, ContactName: in.ContactName,
		Contributions: nonNilContributions(in.Contributions), EntryVersion: 1,
	}
	out, replayed, err := s.mutate(ctx, id, key, tenderID, func(list commercial.Partners, _ time.Time) (change, error) {
		return change{list: append(list, p), out: p, entry: commercial.EntryPartnerRecorded}, nil
	})
	return out, replayed, err
}

// Update changes an entry that is not removed (§7.6.11 steps 4 and 8).
func (s *Partners) Update(ctx context.Context, id identity.Identity, tenderID, partnerID uuid.UUID, version int64, patch commercial.PartnerPatch) (commercial.Partner, error) {
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Partner{}, err
	}
	if patch.Contributions != nil {
		if err := s.checkContributions(ctx, id.TenantID, tenderID, *patch.Contributions); err != nil {
			return commercial.Partner{}, err
		}
	}
	out, _, err := s.mutate(ctx, id, nil, tenderID, func(list commercial.Partners, _ time.Time) (change, error) {
		i, cur, err := entryToChange(list, partnerID, version)
		if err != nil {
			return change{}, err
		}
		if !patch.Touches() {
			return change{list: list, out: cur}, nil
		}
		next := patch.Apply(cur)
		list[i] = next
		return change{list: list, out: next, entry: commercial.EntryPartnerChanged}, nil
	})
	return out, err
}

// Remove marks an entry removed; the entry and its id stay in the list (§7.6.11 step 7).
func (s *Partners) Remove(ctx context.Context, id identity.Identity, tenderID, partnerID uuid.UUID, version int64) (commercial.Partner, error) {
	if err := s.writable(ctx, id, tenderID); err != nil {
		return commercial.Partner{}, err
	}
	out, _, err := s.mutate(ctx, id, nil, tenderID, func(list commercial.Partners, at time.Time) (change, error) {
		i, cur, err := entryToChange(list, partnerID, version)
		if err != nil {
			return change{}, err
		}
		cur.RemovedAt, cur.RemovedBy, cur.EntryVersion = &at, &id.UserID, cur.EntryVersion+1
		list[i] = cur
		return change{list: list, out: cur, entry: commercial.EntryPartnerRemoved}, nil
	})
	return out, err
}

// PartnerRoles names the entries that are not removed for a Submission record (§7.4.15 step 13).
func (s *Partners) PartnerRoles(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.PartnerRole, error) {
	o, err := s.open(ctx, tenantID, tenderID)
	if err != nil {
		return nil, err
	}
	return o.list.Roles(), nil
}

// IsActivePartner reports whether the id names an entry that is not removed (§7.6.11 step 8).
func (s *Partners) IsActivePartner(ctx context.Context, tenantID, tenderID, partnerID uuid.UUID) (bool, error) {
	o, err := s.open(ctx, tenantID, tenderID)
	if err != nil {
		return false, err
	}
	i, ok := o.list.Find(partnerID)
	return ok && !o.list[i].Removed(), nil
}

// change is what a write does to the list. An empty entry type is a request that changes nothing.
type change struct {
	list  commercial.Partners
	out   commercial.Partner
	entry string
}

// entryToChange finds the entry and checks that it can change: it exists, is not removed and the caller holds its
// current version (§7.6.11 steps 4 and 8).
func entryToChange(list commercial.Partners, partnerID uuid.UUID, version int64) (int, commercial.Partner, error) {
	i, ok := list.Find(partnerID)
	if !ok {
		return 0, commercial.Partner{}, errcode.New(errcode.PartnerNotFound, "")
	}
	cur := list[i]
	if cur.Removed() {
		return 0, cur, errcode.New(errcode.PartnerRemoved, "")
	}
	if cur.EntryVersion != version {
		return 0, cur, errcode.New(errcode.OptimisticLockConflict, "").With("current_entry_version", cur.EntryVersion)
	}
	return i, cur, nil
}

// mutate reads and decrypts the list, applies the change, checks the rules and seals the list before the transaction,
// because the key service is a peer. The transaction locks the Tender, replaces the ciphertext only when it is still the
// one that was read, and appends the entry. A list that another write changed in between is read again (§7.6.11 step 2).
func (s *Partners) mutate(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, fn func(commercial.Partners, time.Time) (change, error)) (
	commercial.Partner, bool, error,
) {
	for range partnerAttempts {
		o, err := s.open(ctx, id.TenantID, tenderID)
		if err != nil {
			return commercial.Partner{}, false, err
		}
		at := s.now().UTC()
		c, err := fn(o.list, at)
		if err != nil {
			return commercial.Partner{}, false, err
		}
		if c.entry == "" {
			return c.out, false, nil
		}
		if err := c.list.Check(); err != nil {
			// A retry reads the list its own first request may have committed since the lookup, so the key is read once
			// more before the refusal stands (§7.6.11 step 2a).
			res, done, replayErr := s.d.Writes.Replay(ctx, id.TenantID, key)
			if replayErr != nil {
				return commercial.Partner{}, false, replayErr
			}
			if !done {
				return commercial.Partner{}, false, err
			}
			got, err := s.read(ctx, id, tenderID, res.ID)
			return got, true, err
		}
		sealed, err := s.seal(ctx, id.TenantID, tenderID, c.list)
		if err != nil {
			return commercial.Partner{}, false, err
		}
		res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
			locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
			if err != nil {
				return idempotency.Result{}, err
			}
			if locked.State.Closed() {
				return idempotency.Result{}, errcode.New(errcode.TenderClosed, "")
			}
			if err := s.d.Store.Replace(ctx, id.TenantID, tenderID, o.prev, sealed); err != nil {
				if errors.Is(err, commercial.ErrNotFound) {
					return idempotency.Result{}, errPartnerListChanged
				}
				return idempotency.Result{}, err
			}
			_, err = s.d.Evidence.Append(ctx, evidence.Draft{
				ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: at, EntryType: c.entry,
				Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: commercial.PartnerFacts(c.out.ID, id.UserID, at),
				TraceID: id.RequestID,
			})
			return idempotency.Result{Status: 201, Type: resultPartner, ID: c.out.ID}, err
		})
		if errors.Is(err, errPartnerListChanged) {
			continue
		}
		if err == nil && replayed {
			// A concurrent request with the same key committed first, so its partner is the answer.
			got, err := s.read(ctx, id, tenderID, res.ID)
			return got, true, err
		}
		return c.out, replayed, err
	}
	return commercial.Partner{}, false, errcode.New(errcode.OptimisticLockConflict, "")
}

// writable admits a Tender/BD user or a Tender Admin with edit standing on a Tender that is not closed (§7.6.11 step 1).
func (s *Partners) writable(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
			return err
		}
	}
	if t.State.Closed() {
		return errcode.New(errcode.TenderClosed, "")
	}
	return nil
}

// checkContributions refuses a Deliverable or Section that is not the Tender's, naming each field.
func (s *Partners) checkContributions(ctx context.Context, tenantID, tenderID uuid.UUID, cs []commercial.Contribution) error {
	var deliverables, sections []uuid.UUID
	for _, c := range cs {
		if c.DeliverableID != nil {
			deliverables = append(deliverables, *c.DeliverableID)
		}
		if c.SectionID != nil {
			sections = append(sections, *c.SectionID)
		}
	}
	if len(deliverables)+len(sections) == 0 {
		return nil
	}
	badD, badS, err := s.d.Store.Unknown(ctx, tenantID, tenderID, deliverables, sections)
	if err != nil {
		return err
	}
	var fields []errcode.FieldError
	for i, c := range cs {
		if c.DeliverableID != nil && containsID(badD, *c.DeliverableID) {
			fields = append(fields, errcode.FieldError{Field: fmt.Sprintf("contributions[%d].deliverable_id", i), Message: "is not a Deliverable of the Tender"})
		}
		if c.SectionID != nil && containsID(badS, *c.SectionID) {
			fields = append(fields, errcode.FieldError{Field: fmt.Sprintf("contributions[%d].section_id", i), Message: "is not a Section of the Tender"})
		}
	}
	if len(fields) > 0 {
		return errcode.New(errcode.ValidationFailed, "").WithFields(fields...)
	}
	return nil
}

func containsID(ids []uuid.UUID, id uuid.UUID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func nonNilContributions(cs []commercial.Contribution) []commercial.Contribution {
	if cs == nil {
		return []commercial.Contribution{}
	}
	return cs
}

// opened is the list as read, with the ciphertext it came from.
type opened struct {
	prev *string
	list commercial.Partners
}

func (s *Partners) open(ctx context.Context, tenantID, tenderID uuid.UUID) (opened, error) {
	prev, err := s.d.Store.Protected(ctx, tenantID, tenderID)
	if err != nil {
		if errors.Is(err, commercial.ErrNotFound) {
			return opened{}, errcode.New(errcode.TenderNotFound, "")
		}
		return opened{}, err
	}
	o := opened{prev: prev, list: commercial.Partners{}}
	if prev == nil {
		return o, nil
	}
	plain, err := s.d.Crypto.Decrypt(ctx, tenantID, []port.Protected{{Table: commercial.TablePartners, RowID: tenderID, Ciphertext: *prev}})
	if err != nil {
		return opened{}, err
	}
	if err := json.Unmarshal(plain[0], &o.list); err != nil {
		return opened{}, err
	}
	return o, nil
}

func (s *Partners) seal(ctx context.Context, tenantID, tenderID uuid.UUID, list commercial.Partners) (string, error) {
	plain, err := json.Marshal(list)
	if err != nil {
		return "", err
	}
	return s.d.Crypto.Encrypt(ctx, tenantID, commercial.TablePartners, tenderID, plain)
}

// read answers one entry, removed or not, after a replayed creation.
func (s *Partners) read(ctx context.Context, id identity.Identity, tenderID, partnerID uuid.UUID) (commercial.Partner, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Partner{}, err
	}
	o, err := s.open(ctx, id.TenantID, tenderID)
	if err != nil {
		return commercial.Partner{}, err
	}
	i, ok := o.list.Find(partnerID)
	if !ok {
		return commercial.Partner{}, errcode.New(errcode.PartnerNotFound, "")
	}
	return o.list[i], nil
}
