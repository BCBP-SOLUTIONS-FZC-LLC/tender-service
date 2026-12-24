package orgmembership

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
)

// InAny asks Org & Membership, department by department, whether the person is an active member of one of them. A person
// who is no active member of the tenant ends the search (§16.4).
func (d *Departments) InAny(ctx context.Context, tenantID, userID uuid.UUID, departments []uuid.UUID) (bool, error) {
	path := "/api/v1/internal/tenants/" + tenantID.String() + "/members/" + userID.String() + "/eligibility?required_level=preparator&department_id="
	for _, department := range departments {
		var resp struct {
			Eligible bool   `json:"eligible"`
			Reason   string `json:"reason"`
		}
		err := d.peer.Do(ctx, peer.Call{
			Operation: "department_members", Method: http.MethodGet, Path: path + department.String(), Tenant: tenantID, Caller: peer.System,
			Timeout: d.timeout, Retries: 1, Response: &resp,
		})
		if err != nil {
			return false, d.failure(err)
		}
		if resp.Eligible {
			return true, nil
		}
		if resp.Reason == "not_member" || resp.Reason == "member_not_active" {
			return false, nil
		}
	}
	return false, nil
}
