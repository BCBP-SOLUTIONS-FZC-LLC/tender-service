package lifecycle

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func validDelivery() Delivery {
	return Delivery{
		MessageRef: "m1", ReceivedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), SenderCheck: "passed", Subject: "Invitation",
		MailKind: "new_enquiry", MailKindSource: "rule",
		Attachments: []DeliveredFile{{UploadID: uuid.New(), Name: "a.pdf", MediaType: "application/pdf", SizeBytes: 3, SHA256: strings.Repeat("a", 64), LinkNo: new(1)}},
		LeftOut:     []LeftOutFile{{Name: "big.iso", Reason: "too_large"}},
		Links: []DeliveredLink{{URL: "https://x/a", Result: "fetched"}, {URL: "https://x/b", Result: "needs_download", Reason: "folder"},
			{URL: "https://x/c"}},
	}
}

func invalidFields(d Delivery) []string {
	var out []string
	for _, f := range d.Invalid() {
		out = append(out, f.Field)
	}
	return out
}

func TestDeliveryRefusesWhatTheSchemaDoes(t *testing.T) {
	assert.Empty(t, invalidFields(validDelivery()))
	long := strings.Repeat("x", 1001)
	cases := []struct {
		field string
		f     func(*Delivery)
	}{
		{"message_ref", func(d *Delivery) { d.MessageRef = "" }},
		{"message_ref", func(d *Delivery) { d.MessageRef = strings.Repeat("x", 201) }},
		{"received_at", func(d *Delivery) { d.ReceivedAt = time.Time{} }},
		{"internet_message_id", func(d *Delivery) { d.InternetMessageID = long }},
		{"thread_refs", func(d *Delivery) { d.ThreadRefs = make([]string, 51) }},
		{"thread_refs[0]", func(d *Delivery) { d.ThreadRefs = []string{long} }},
		{"sender", func(d *Delivery) { d.Sender = new("") }},
		{"sender_check", func(d *Delivery) { d.SenderCheck = "ok" }},
		{"subject", func(d *Delivery) { d.Subject = long }},
		{"message_text", func(d *Delivery) { d.MessageText = strings.Repeat("x", 2<<20+1) }},
		{"mail_kind", func(d *Delivery) { d.MailKind = "spam" }},
		{"mail_kind_source", func(d *Delivery) { d.MailKindSource = "guess" }},
		{"mail_kind_confidence", func(d *Delivery) { d.MailKindConfidence = new(0.5) }},
		{"mail_kind_confidence", func(d *Delivery) { d.MailKindSource, d.MailKindConfidence = "ai", new(1.5) }},
		{"attachments", func(d *Delivery) { d.Attachments = make([]DeliveredFile, 101) }},
		{"attachments[0].name", func(d *Delivery) { d.Attachments[0].Name = "a/b" }},
		{"attachments[0].name", func(d *Delivery) { d.Attachments[0].Name = `a\b` }},
		{"attachments[0].name", func(d *Delivery) { d.Attachments[0].Name = "a\x00" }},
		{"attachments[0].name", func(d *Delivery) { d.Attachments[0].Name = strings.Repeat("é", 128) }},
		{"attachments[0].media_type", func(d *Delivery) { d.Attachments[0].MediaType = "text/plain; charset=utf-8" }},
		{"attachments[0].size_bytes", func(d *Delivery) { d.Attachments[0].SizeBytes = 0 }},
		{"attachments[0].sha256", func(d *Delivery) { d.Attachments[0].SHA256 = "ab" }},
		{"attachments[0].document_role", func(d *Delivery) { d.Attachments[0].DocumentRole = new(strings.Repeat("r", 65)) }},
		{"attachments[0].upload_id", func(d *Delivery) { d.Attachments[0].UploadID = uuid.Nil }},
		{"attachments[1].upload_id", func(d *Delivery) {
			d.Attachments = append(d.Attachments, d.Attachments[0])
			d.Attachments[1].LinkNo = nil
		}},
		{"attachments[0].mail_path", func(d *Delivery) { d.Attachments[0].MailPath = []string{"a", "b", "c", "d"} }},
		{"attachments[0].mail_path", func(d *Delivery) { d.Attachments[0].MailPath = []string{long} }},
		{"attachments[0].link_no", func(d *Delivery) { d.Attachments[0].LinkNo = new(3) }},
		{"attachments[0].link_no", func(d *Delivery) { d.Attachments[0].LinkNo = new(9) }},
		{"links[0].result", func(d *Delivery) { d.Attachments[0].LinkNo = nil }},
		{"left_out", func(d *Delivery) { d.LeftOut = make([]LeftOutFile, 101) }},
		{"left_out[0].name", func(d *Delivery) { d.LeftOut[0].Name = "" }},
		{"left_out[0].reason", func(d *Delivery) { d.LeftOut[0].Reason = "dull" }},
		{"left_out_more_count", func(d *Delivery) { d.LeftOutMore = -1 }},
		{"links", func(d *Delivery) { d.Links = make([]DeliveredLink, 101) }},
		{"links[2].url", func(d *Delivery) { d.Links[2].URL = strings.Repeat("u", 2049) }},
		{"links[2].text", func(d *Delivery) { d.Links[2].Text = strings.Repeat("t", 201) }},
		{"links[2].reason", func(d *Delivery) { d.Links[2].Reason = "folder" }},
		{"links[1].reason", func(d *Delivery) { d.Links[1].Reason = "" }},
		{"links[2].result", func(d *Delivery) { d.Links[2].Result = "uploaded" }},
		{"links_more_count", func(d *Delivery) { d.LinksMore = -1 }},
	}
	for _, c := range cases {
		d := validDelivery()
		c.f(&d)
		assert.Contains(t, invalidFields(d), c.field)
	}
}
