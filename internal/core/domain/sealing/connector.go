package sealing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Reasons a connector step cannot be recorded as a Submission record by itself (§7.4.17 steps 1 and 4). Each one writes
// the terminal-failure record `connector_submission_record`, so a person records the issue by hand.
const (
	ConnectorNoOutputs          = "no_mapped_outputs"
	ConnectorNoChannel          = "no_channel"
	ConnectorKindUnsupported    = "kind_unsupported"
	ConnectorOutputsInvalid     = "outputs_invalid"
	ConnectorAttachmentsUnknown = "attachments_unknown"
)

// maxConnectorRecipients bounds the recipients one step records, so the idempotency row that holds them stays small.
const maxConnectorRecipients = 200

// connectorChannels are the Submission channels of the connector types that issue a record (§7.4.17 step 2).
var connectorChannels = map[string]string{"send-email": "email"}

// connectorKinds are the kinds a record can hold with no proof of delivery, submission package or Package (§7.4.17).
var connectorKinds = []SubmissionKind{SubmissionEOI, SubmissionPrequal, SubmissionClarification, SubmissionClientLetter}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ConnectorRefusal is a connector step whose outputs cannot make a record.
type ConnectorRefusal struct {
	Reason string
	Detail string
}

func (r *ConnectorRefusal) Error() string {
	if r.Detail == "" {
		return "connector step cannot be recorded: " + r.Reason
	}
	return fmt.Sprintf("connector step cannot be recorded: %s: %s", r.Reason, r.Detail)
}

// ConnectorAttachment is the name and hash of a file a send step attached.
type ConnectorAttachment struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// ConnectorRecord is what a completed send step sent, as the sealed record states it (§7.4.17).
type ConnectorRecord struct {
	Kind        SubmissionKind        `json:"kind"`
	Channel     string                `json:"channel"`
	Recipients  []string              `json:"recipients"`
	Attachments []ConnectorAttachment `json:"attachments"`
	SentAt      time.Time             `json:"sent_at"`
	MessageID   string                `json:"message_id,omitempty"`
}

// connectorOutputs is the contract of the send connector's outputs. Attachments is a pointer to tell an empty list from
// a missing key: a missing key means the hashes are unknown.
type connectorOutputs struct {
	Recipients  []string               `json:"recipients"`
	Attachments *[]ConnectorAttachment `json:"attachments"`
	SentAt      *string                `json:"sentAt"`
	MessageID   string                 `json:"messageId"`
}

// ConnectorRecordFromOutputs reads the record of a send step from its mapped outputs. A Submission record needs no proof,
// so a kind that needs one, a submission package or a Package cannot be held (§7.4.17, §7.4.15 steps 5, 9 and 10).
func ConnectorRecordFromOutputs(connectorType string, kind SubmissionKind, outputs json.RawMessage, eventTime time.Time) (ConnectorRecord, error) {
	refuse := func(reason, detail string) (ConnectorRecord, error) {
		return ConnectorRecord{}, &ConnectorRefusal{Reason: reason, Detail: detail}
	}
	channel, ok := connectorChannels[connectorType]
	if !ok {
		return refuse(ConnectorNoChannel, connectorType)
	}
	if !slices.Contains(connectorKinds, kind) {
		return refuse(ConnectorKindUnsupported, string(kind))
	}
	if len(bytes.TrimSpace(outputs)) == 0 || bytes.Equal(bytes.TrimSpace(outputs), []byte("null")) {
		return refuse(ConnectorNoOutputs, "")
	}
	var in connectorOutputs
	if err := json.Unmarshal(outputs, &in); err != nil {
		return refuse(ConnectorOutputsInvalid, "the outputs do not read as the send connector's outputs")
	}
	if len(in.Recipients) == 0 || len(in.Recipients) > maxConnectorRecipients {
		return refuse(ConnectorOutputsInvalid, "recipients")
	}
	for _, r := range in.Recipients {
		if strings.TrimSpace(r) == "" {
			return refuse(ConnectorOutputsInvalid, "recipients")
		}
	}
	if in.Attachments == nil {
		return refuse(ConnectorAttachmentsUnknown, "")
	}
	if len(*in.Attachments) > maxAttachments {
		return refuse(ConnectorOutputsInvalid, "attachments")
	}
	for _, a := range *in.Attachments {
		if a.Name == "" || len([]rune(a.Name)) > maxExternalInputName || !sha256Hex.MatchString(a.SHA256) {
			return refuse(ConnectorOutputsInvalid, "attachments")
		}
	}
	sent := eventTime
	if in.SentAt != nil {
		t, err := time.Parse(time.RFC3339, *in.SentAt)
		if err != nil {
			return refuse(ConnectorOutputsInvalid, "sentAt")
		}
		sent = t
	}
	return ConnectorRecord{Kind: kind, Channel: channel, Recipients: in.Recipients, Attachments: *in.Attachments, SentAt: sent.UTC(), MessageID: in.MessageID}, nil
}
