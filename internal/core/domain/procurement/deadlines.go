package procurement

import (
	"strconv"
	"time"

	"github.com/google/uuid"
)

const (
	CausePackageClosed      = "package_closed"
	CauseOfferArrived       = "offer_arrived"
	DeadlinePackageOfferDue = "package_offer_due"
	ReminderLead            = 24 * time.Hour
)

var reminderSpace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tender-service/package-reminder"))

func ReminderEnvelopeID(packageID uuid.UUID, round int, due time.Time) uuid.UUID {
	return uuid.NewSHA1(reminderSpace, []byte(packageID.String()+"/"+strconv.Itoa(round)+"/"+due.UTC().Format(time.RFC3339Nano)))
}

func ReminderEvent(p Package, outstanding int, occurred time.Time) map[string]any {
	return map[string]any{
		"tender_id": p.TenderID, "deadline_kind": DeadlinePackageOfferDue, "due_at": p.OfferDueAt.UTC(), "subject_id": p.ID,
		"outstanding_count": outstanding, "recipients": []map[string]any{}, "occurred_at": occurred.UTC(),
	}
}
