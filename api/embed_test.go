package apispec

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestEmbeddedContractsArePresent(t *testing.T) {
	assert.Contains(t, string(OpenAPI), "openapi:")
	assert.Contains(t, string(AsyncAPI), "asyncapi:")
}

func TestOperations(t *testing.T) {
	ops, err := Operations()
	require.NoError(t, err)
	assert.Len(t, ops, 207, "the OpenAPI file holds 207 operations")
	assert.True(t, ops["GET /api/v1/tenders"])
}

func TestOperationsAndMessagesReturnACopyEachCall(t *testing.T) {
	ops, err := Operations()
	require.NoError(t, err)
	delete(ops, "GET /api/v1/tenders")
	ops["GET /not-in-the-spec"] = true
	again, err := Operations()
	require.NoError(t, err)
	assert.True(t, again["GET /api/v1/tenders"])
	assert.False(t, again["GET /not-in-the-spec"])

	msgs, err := Messages()
	require.NoError(t, err)
	delete(msgs, "TenderReceived")
	msgsAgain, err := Messages()
	require.NoError(t, err)
	assert.True(t, msgsAgain["TenderReceived"])
}

func TestOperationsIgnoresPathLevelKeysAndRejectsMalformedYAML(t *testing.T) {
	ops, err := operations([]byte("paths:\n  /x:\n    parameters: []\n    get: {}\n"))
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"GET /x": true}, ops)
	_, err = operations([]byte("paths: ["))
	assert.ErrorContains(t, err, "api/openapi.yaml")
}

func TestCreateDecisionRouteListsRiskProfileRequiredAmongItsConflicts(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Codes map[string][]string `yaml:"x-error-codes"`
		} `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(OpenAPI, &spec))

	op := spec.Paths["/api/v1/tenders/{tender_id}/decisions"]["post"]

	assert.Contains(t, op.Codes["409"], "RISK_PROFILE_REQUIRED", "§5.2.4.1")
}

func TestDecisionApprovalRouteListsApproverAlreadyActedAmongItsConflicts(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Codes map[string][]string `yaml:"x-error-codes"`
		} `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(OpenAPI, &spec))

	op := spec.Paths["/api/v1/tenders/{tender_id}/decisions/{decision_id}/approvals"]["post"]

	assert.Contains(t, op.Codes["409"], "APPROVER_ALREADY_ACTED", "§5.2.4.1")
}

func TestTenantSettingsSchemasCarryReturnablesHardStop(t *testing.T) {
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Type string `yaml:"type"`
				} `yaml:"properties"`
				Required []string `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(OpenAPI, &spec))

	answer, patch := spec.Components.Schemas["TenantSettings"], spec.Components.Schemas["TenantSettingsPatch"]

	assert.Equal(t, "boolean", answer.Properties["returnables_hard_stop"].Type, "§5.2.6.7.2 response")
	assert.Contains(t, answer.Required, "returnables_hard_stop")
	assert.Equal(t, "boolean", patch.Properties["returnables_hard_stop"].Type, "§5.2.6.7.2 request")
	assert.NotContains(t, patch.Required, "returnables_hard_stop")
}

func TestSubmissionRecordingRouteListsReturnablesOutstandingAmongItsConflicts(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Codes map[string][]string `yaml:"x-error-codes"`
		} `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(OpenAPI, &spec))

	op := spec.Paths["/api/v1/tenders/{tender_id}/submissions"]["post"]

	assert.Contains(t, op.Codes["409"], "RETURNABLES_OUTSTANDING", "§7.4.15 step 5")
}

func TestProducedListsTheMessagesOfTheTenderEventsChannel(t *testing.T) {
	got, err := Produced()
	require.NoError(t, err)

	assert.Equal(t, "TenderReceived", got[0], "file order")
	assert.Contains(t, got, "TenderActivated")
	assert.NotContains(t, got, "TenantStateChanged", "a consumed event is no produced event")
	all, err := Messages()
	require.NoError(t, err)
	for _, name := range got {
		assert.True(t, all[name], "%s is a message of the components", name)
	}
	assert.Len(t, got, len(slicesDistinct(got)), "no name is listed twice")
}

func slicesDistinct(names []string) map[string]bool {
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out
}

func TestProducedRejectsMalformedYAMLAndAFileWithoutTheChannel(t *testing.T) {
	_, err := produced([]byte("channels: ["))
	assert.ErrorContains(t, err, "api/asyncapi.yaml")
	_, err = produced([]byte("channels:\n  other/events: {}\n"))
	assert.ErrorContains(t, err, "tender/events")
}

func TestConsumedMembershipPayloadsFollowIAM(t *testing.T) {
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(AsyncAPI, &spec))

	assert.ElementsMatch(t, []string{"tenant_id", "user_id"}, spec.Components.Schemas["MembershipRevokedPayload"].Required)
	assert.ElementsMatch(t,
		[]string{"tenant_id", "status", "previous_status", "plan", "previous_plan", "changed_at", "cause"},
		spec.Components.Schemas["TenantStateChangedPayload"].Required)
}

func TestSubscriberQueuesListOnlyProducedEvents(t *testing.T) {
	var spec struct {
		Channels map[string]struct {
			Queues map[string][]string `yaml:"x-subscriber-queues"`
		} `yaml:"channels"`
	}
	require.NoError(t, yaml.Unmarshal(AsyncAPI, &spec))
	produced, err := Produced()
	require.NoError(t, err)

	queues := spec.Channels["tender/events"].Queues

	assert.Contains(t, queues["tender-audit-q"], "TenderReceived")
	for queue, events := range queues {
		assert.Subset(t, produced, events, queue)
		assert.Len(t, events, len(slicesDistinct(events)), "%s lists no event twice", queue)
	}
}

func TestMessages(t *testing.T) {
	got, err := Messages()
	require.NoError(t, err)
	assert.True(t, got["TenderReceived"])
	assert.False(t, got["TenderRecorded"], "an evidence entry is no event")
	_, err = messages([]byte("components: ["))
	assert.ErrorContains(t, err, "api/asyncapi.yaml")
}
