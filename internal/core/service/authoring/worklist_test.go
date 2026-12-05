package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

func TestDropUngrantedKeepsEveryGrantedRestrictedItem(t *testing.T) {
	tenders := ids(120)
	var items []WorkItem
	for _, tender := range tenders {
		items = append(items, WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: tender}, Step: authoring.TierReview, restricted: true})
	}
	items = append(items,
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: tenders[0]}, Step: authoring.TierApprove, restricted: true},
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: authoring.TierReview},
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: authoring.TierReview, restricted: true})
	g := newPeerGrants(tenders)
	r := &Reads{d: ReadsDeps{Grants: g}, now: time.Now}

	got := r.dropUngranted(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, items)
	assert.Len(t, got, 122, "the 120 granted items, the second item of a granted Tender and the unrestricted item stay; the ungranted one goes")
	assert.Equal(t, []int{50, 50, 21}, g.sizes, "one pair per distinct restricted Tender, in batches the peer takes")
}
