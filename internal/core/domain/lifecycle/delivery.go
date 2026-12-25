package lifecycle

import (
	"fmt"
	"mime"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// DeliveredFile is one attachment of a delivery, in the shared file format of LLD §16.14.
type DeliveredFile struct {
	UploadID     uuid.UUID
	Name         string
	MediaType    string
	SizeBytes    int64
	SHA256       string
	DocumentRole *string
	MailPath     []string
	LinkNo       *int
}

// DeliveredLink is one link of the mail text. A file link has a Result, and a Reason when it needs a download.
type DeliveredLink struct {
	URL    string
	Text   string
	Result string
	Reason string
}

// Delivery is one mail the intake hands over (LLD §5.2.1.12.3).
type Delivery struct {
	MessageRef         string
	ReceivedAt         time.Time
	InternetMessageID  string
	ThreadRefs         []string
	Sender             *string
	SenderCheck        string
	Subject            string
	MessageText        string
	TextTruncated      bool
	Unreadable         bool
	MailKind           string
	MailKindSource     string
	MailKindConfidence *float64
	Attachments        []DeliveredFile
	LeftOut            []LeftOutFile
	LeftOutMore        int
	Links              []DeliveredLink
	LinksMore          int
}

const (
	maxMailItems   = 100
	maxMailText    = 2 << 20
	maxThreadRefs  = 50
	maxMessageID   = 998
	maxFileName    = 255
	maxMailPath    = 3
	maxRole        = 64
	LinkNeedsFetch = "needs_download"
	linkWasFetched = "fetched"
)

var (
	senderChecks = []string{SenderPassed, SenderFailed, SenderUnknown}
	mailKinds    = []string{MailNewEnquiry, "addendum", "clarification_reply", "tender_correspondence", "unrelated", "unsure"}
	kindSources  = []string{"platform", "settings", "rule", "ai", "none", "person"}
	leftReasons  = []string{"too_large", "type_not_allowed", "too_many", "too_deep", "encrypted", "decorative", "calendar_entry", "damaged"}
	linkReasons  = []string{
		"folder", "no_access", "too_large", "type_not_allowed", "too_many", "not_supported", "sender_not_trusted", "daily_limit", "fetch_failed",
	}
	hexHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Invalid lists every field the request schema refuses (LLD §5.2.1.12.3, §12.10).
func (d Delivery) Invalid() []*errcode.FieldError {
	var bad []*errcode.FieldError
	check := func(ok bool, field, msg string) {
		if !ok {
			bad = append(bad, &errcode.FieldError{Field: field, Message: msg})
		}
	}
	within := func(s string, lo, hi int) bool { n := utf8.RuneCountInString(s); return n >= lo && n <= hi }
	check(within(d.MessageRef, 1, 200), "message_ref", "is 1 to 200 characters")
	check(!d.ReceivedAt.IsZero(), "received_at", "is required")
	check(within(d.InternetMessageID, 0, maxMessageID), "internet_message_id", "is too long")
	check(len(d.ThreadRefs) <= maxThreadRefs, "thread_refs", "holds at most 50")
	for i, r := range d.ThreadRefs {
		check(within(r, 0, maxMessageID), fmt.Sprintf("thread_refs[%d]", i), "is too long")
	}
	check(d.Sender == nil || within(*d.Sender, 1, 320), "sender", "is 1 to 320 characters")
	check(slices.Contains(senderChecks, d.SenderCheck), "sender_check", "is not a sender check")
	check(within(d.Subject, 0, 1000), "subject", "is too long")
	check(len(d.MessageText) <= maxMailText, "message_text", "is over 2 MiB")
	check(slices.Contains(mailKinds, d.MailKind), "mail_kind", "is not a kind of mail")
	check(slices.Contains(kindSources, d.MailKindSource), "mail_kind_source", "is not a source")
	check(d.MailKindConfidence == nil || (d.MailKindSource == "ai" && *d.MailKindConfidence >= 0 && *d.MailKindConfidence <= 1),
		"mail_kind_confidence", "is 0 to 1 and set only for ai")
	check(d.LeftOutMore >= 0, "left_out_more_count", "is negative")
	check(d.LinksMore >= 0, "links_more_count", "is negative")

	check(len(d.LeftOut) <= maxMailItems, "left_out", "holds at most 100")
	for i, f := range d.LeftOut[:min(len(d.LeftOut), maxMailItems)] {
		check(validFileName(f.Name), fmt.Sprintf("left_out[%d].name", i), "is not a file name")
		check(slices.Contains(leftReasons, f.Reason), fmt.Sprintf("left_out[%d].reason", i), "is not a reason")
	}

	check(len(d.Links) <= maxMailItems, "links", "holds at most 100")
	links := d.Links[:min(len(d.Links), maxMailItems)]
	check(len(d.Attachments) <= maxMailItems, "attachments", "holds at most 100")
	files := d.Attachments[:min(len(d.Attachments), maxMailItems)]
	seen := map[uuid.UUID]bool{}
	named := map[int]int{}
	for i, f := range files {
		at := func(name string) string { return fmt.Sprintf("attachments[%d].%s", i, name) }
		check(f.UploadID != uuid.Nil && !seen[f.UploadID], at("upload_id"), "is a slot of its own")
		seen[f.UploadID] = true
		check(validFileName(f.Name), at("name"), "is not a file name")
		check(validMailMediaType(f.MediaType), at("media_type"), "is not a media type without parameters")
		check(f.SizeBytes > 0, at("size_bytes"), "is not a positive size")
		check(hexHash.MatchString(f.SHA256), at("sha256"), "is not a lower-case hex SHA-256")
		check(f.DocumentRole == nil || within(*f.DocumentRole, 0, maxRole), at("document_role"), "is over 64 characters")
		long := slices.ContainsFunc(f.MailPath, func(s string) bool { return len(s) > maxFileName })
		check(len(f.MailPath) <= maxMailPath && !long, at("mail_path"), "holds at most 3 subjects of 255 bytes")
		if f.LinkNo != nil {
			n := *f.LinkNo
			named[n]++
			check(n >= 1 && n <= len(links) && links[n-1].Result == linkWasFetched && named[n] == 1, at("link_no"), "names no fetched link of its own")
		}
	}
	for i, l := range links {
		at := func(name string) string { return fmt.Sprintf("links[%d].%s", i, name) }
		check(within(l.URL, 0, 2048), at("url"), "is too long")
		check(within(l.Text, 0, 200), at("text"), "is too long")
		check(l.Result == "" || (l.Result == linkWasFetched && named[i+1] > 0) || l.Result == LinkNeedsFetch, at("result"),
			"is fetched with an attachment, or needs_download")
		if l.Result == LinkNeedsFetch {
			check(slices.Contains(linkReasons, l.Reason), at("reason"), "says why the file was not fetched")
		} else {
			check(l.Reason == "", at("reason"), "is set with needs_download only")
		}
	}
	return bad
}

func validFileName(s string) bool {
	return len(s) >= 1 && len(s) <= maxFileName && utf8.ValidString(s) && !strings.ContainsAny(s, `/\`) &&
		!strings.ContainsFunc(s, unicode.IsControl)
}

func validMailMediaType(s string) bool {
	t, params, err := mime.ParseMediaType(s)
	return err == nil && len(params) == 0 && t == s && strings.Contains(t, "/") && len(s) <= maxFileName
}

// Content is the object the delivery encrypts, with the mail path of each attachment by its version id.
func (d Delivery) Content() HandoverContent {
	c := HandoverContent{
		Subject: d.Subject, Sender: d.Sender, Text: d.MessageText, TextTruncated: d.TextTruncated, LeftOut: d.LeftOut,
		LeftOutMore: d.LeftOutMore, LinksMore: d.LinksMore, Links: make([]MailLink, len(d.Links)), MailPaths: map[uuid.UUID][]string{},
	}
	for i, l := range d.Links {
		c.Links[i] = MailLink{URL: l.URL, Text: l.Text}
	}
	for _, f := range d.Attachments {
		if len(f.MailPath) > 0 {
			c.MailPaths[f.UploadID] = f.MailPath
		}
	}
	return c
}

// FileLinks are the rows of the delivery's file links.
func (d Delivery) FileLinks() []FileLink {
	var out []FileLink
	for i, l := range d.Links {
		if l.Result == "" {
			continue
		}
		link := FileLink{LinkNo: i + 1, State: LinkState(l.Result)}
		if l.Reason != "" {
			link.Reason = &l.Reason
		}
		out = append(out, link)
	}
	return out
}
