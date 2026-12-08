package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// holderPage is the page size of the grant list read for a restricted Tender's recipients.
const holderPage = 500

// WithGrantList names the Tender ACL Service's system grant list, which Holders reads (§6.2.3.1).
func (s *Tenders) WithGrantList(l portlc.SystemGrantList) *Tenders {
	s.grantList = l
	return s
}

// Holders lists the users with an unexpired grant of at least view level on a restricted Tender, other than the actor.
// Every page is read; a failed read leaves no unconfirmed user (§6.2.3.1 rule 2).
func (s *Tenders) Holders(ctx context.Context, t lifecycle.Tender, actor uuid.UUID) []uuid.UUID {
	if !t.Restricted || s.grantList == nil {
		return nil
	}
	var users []uuid.UUID
	now := s.now()
	for offset := 0; ; offset += holderPage {
		page, more, err := s.grantList.SystemGrants(ctx, t.TenantID, t.ID, holderPage, offset)
		if err != nil {
			return nil
		}
		for _, g := range page {
			if g.UserID != actor && (access.Grant{Level: g.Level, ExpiresAt: g.ExpiresAt}).Allows(access.LevelView, now) {
				users = append(users, g.UserID)
			}
		}
		if !more {
			return users
		}
	}
}

// workingRecipients lists who an event about a Tender in the caller's transaction tells: the Tender's working
// departments on an ordinary Tender, the grant holders read before the transaction on a restricted one (§6.2.3.1).
func workingRecipients(ctx context.Context, store portlc.Store, t lifecycle.Tender, holders []uuid.UUID) ([]map[string]any, error) {
	var working []uuid.UUID
	if !t.Restricted {
		var err error
		if working, err = store.WorkingDepartments(ctx, t.TenantID, t.ID); err != nil {
			return nil, err
		}
	}
	return lifecycle.Recipients(t.Restricted, working, holders), nil
}
