package authoring

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestFileRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	sum := strings.Repeat("a", 64)
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, d+"/file-upload-urls", true, true),
		family(http.MethodPut, d+"/file", true, true),
		[]refusal{
			invalid("an upload with no name", http.MethodPost, d+"/file-upload-urls", "",
				`{"media_type":"application/pdf","size_bytes":3,"sha256":"`+sum+`"}`, "file_name", jsonKey...),
			invalid("an upload with no size", http.MethodPost, d+"/file-upload-urls", "",
				`{"file_name":"a.pdf","media_type":"application/pdf","sha256":"`+sum+`"}`, "size_bytes", jsonKey...),
			invalid("an upload with a checksum that is not lower-case hex", http.MethodPost, d+"/file-upload-urls", "",
				`{"file_name":"a.pdf","media_type":"application/pdf","size_bytes":3,"sha256":"`+strings.ToUpper(sum)+`"}`, "sha256", jsonKey...),
			invalid("a confirmation with no upload", http.MethodPut, d+"/file", "", `{"sha256":"`+sum+`","section_record_version":1}`, "upload_id", jsonKey...),
			invalid("a confirmation with no Section record version", http.MethodPut, d+"/file", "",
				`{"upload_id":"00000000-0000-0000-0000-000000000001","sha256":"`+sum+`"}`, "section_record_version", jsonKey...),
			invalid("a confirmation with no checksum", http.MethodPut, d+"/file", "",
				`{"upload_id":"00000000-0000-0000-0000-000000000001","section_record_version":1}`, "sha256", jsonKey...),
		},
	))
}
