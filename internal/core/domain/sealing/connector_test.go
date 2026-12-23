package sealing

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	hashA        = strings.Repeat("a", 64)
	eventTime    = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	okOutputs    = `{"recipients":["a@x.example","b@x.example"],"attachments":[{"name":"offer.pdf","sha256":"` + hashA + `"}],"sentAt":"2026-03-04T05:00:00+02:00","messageId":"<m1>"}`
	noAttachment = `{"recipients":["a@x.example"],"attachments":[]}`
)

func TestConnectorRecordFromOutputs(t *testing.T) {
	got, err := ConnectorRecordFromOutputs("send-email", SubmissionClarification, json.RawMessage(okOutputs), eventTime)
	require.NoError(t, err)
	assert.Equal(t, "email", got.Channel)
	assert.Equal(t, SubmissionClarification, got.Kind)
	assert.Equal(t, []string{"a@x.example", "b@x.example"}, got.Recipients)
	assert.Equal(t, []ConnectorAttachment{{Name: "offer.pdf", SHA256: hashA}}, got.Attachments)
	assert.True(t, time.Date(2026, 3, 4, 3, 0, 0, 0, time.UTC).Equal(got.SentAt), "sentAt is read as RFC 3339")
	assert.Equal(t, "<m1>", got.MessageID)

	got, err = ConnectorRecordFromOutputs("send-email", SubmissionClientLetter, json.RawMessage(noAttachment), eventTime)
	require.NoError(t, err)
	assert.True(t, eventTime.Equal(got.SentAt), "a step with no sentAt takes the event time")
	assert.NotNil(t, got.Attachments, "a mail with no attachment holds an empty list")
	assert.Empty(t, got.Attachments)
}

func TestConnectorRecordAttachmentNameLimitCountsCharacters(t *testing.T) {
	name := strings.Repeat("ع", maxExternalInputName)
	outputs := `{"recipients":["a@x.example"],"attachments":[{"name":"` + name + `","sha256":"` + hashA + `"}]}`

	got, err := ConnectorRecordFromOutputs("send-email", SubmissionClientLetter, json.RawMessage(outputs), eventTime)

	require.NoError(t, err, "200 characters are within the limit whatever their bytes")
	assert.Equal(t, name, got.Attachments[0].Name)
}

func TestConnectorRecordRefusals(t *testing.T) {
	long := strings.Repeat("n", maxExternalInputName+1)
	many := make([]string, maxConnectorRecipients+1)
	for i := range many {
		many[i] = "a@x.example"
	}
	manyJSON, err := json.Marshal(many)
	require.NoError(t, err)
	cases := map[string]struct {
		connector string
		kind      SubmissionKind
		outputs   string
		reason    string
	}{
		"no outputs":               {"send-email", SubmissionClarification, ``, ConnectorNoOutputs},
		"null outputs":             {"send-email", SubmissionClarification, `null`, ConnectorNoOutputs},
		"no channel":               {"post-letter", SubmissionClarification, okOutputs, ConnectorNoChannel},
		"main offer":               {"send-email", SubmissionMainOffer, okOutputs, ConnectorKindUnsupported},
		"revised offer":            {"send-email", SubmissionRevisedOffer, okOutputs, ConnectorKindUnsupported},
		"vendor package":           {"send-email", SubmissionVendorPackage, okOutputs, ConnectorKindUnsupported},
		"unknown kind":             {"send-email", SubmissionKind("other"), okOutputs, ConnectorKindUnsupported},
		"outputs not an object":    {"send-email", SubmissionClarification, `[1]`, ConnectorOutputsInvalid},
		"no recipients key":        {"send-email", SubmissionClarification, `{"attachments":[]}`, ConnectorOutputsInvalid},
		"empty recipients":         {"send-email", SubmissionClarification, `{"recipients":[],"attachments":[]}`, ConnectorOutputsInvalid},
		"blank recipient":          {"send-email", SubmissionClarification, `{"recipients":[" "],"attachments":[]}`, ConnectorOutputsInvalid},
		"too many recipients":      {"send-email", SubmissionClarification, `{"recipients":` + string(manyJSON) + `,"attachments":[]}`, ConnectorOutputsInvalid},
		"no attachments key":       {"send-email", SubmissionClarification, `{"recipients":["a@x.example"]}`, ConnectorAttachmentsUnknown},
		"null attachments":         {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":null}`, ConnectorAttachmentsUnknown},
		"attachment without name":  {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":[{"sha256":"` + hashA + `"}]}`, ConnectorOutputsInvalid},
		"attachment long name":     {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":[{"name":"` + long + `","sha256":"` + hashA + `"}]}`, ConnectorOutputsInvalid},
		"attachment bad hash":      {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":[{"name":"a","sha256":"ABC"}]}`, ConnectorOutputsInvalid},
		"attachments not an array": {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":"x"}`, ConnectorOutputsInvalid},
		"bad sentAt":               {"send-email", SubmissionClarification, `{"recipients":["a@x.example"],"attachments":[],"sentAt":"yesterday"}`, ConnectorOutputsInvalid},
	}
	for name, c := range cases {
		_, err := ConnectorRecordFromOutputs(c.connector, c.kind, json.RawMessage(c.outputs), eventTime)
		var refused *ConnectorRefusal
		require.ErrorAs(t, err, &refused, name)
		assert.Equal(t, c.reason, refused.Reason, name)
	}
}

func TestConnectorAttachmentLimit(t *testing.T) {
	var items []string
	for i := 0; i <= maxAttachments; i++ {
		items = append(items, `{"name":"f","sha256":"`+hashA+`"}`)
	}
	raw := `{"recipients":["a@x.example"],"attachments":[` + strings.Join(items, ",") + `]}`
	_, err := ConnectorRecordFromOutputs("send-email", SubmissionClarification, json.RawMessage(raw), eventTime)
	var refused *ConnectorRefusal
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, ConnectorOutputsInvalid, refused.Reason)
	assert.Contains(t, refused.Error(), ConnectorOutputsInvalid)
}
