package sealing_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

func TestPlainRendersAPDF(t *testing.T) {
	pdf, err := svcseal.Plain(portauth.RenderSource{Title: "Technical offer", Sections: []portauth.RenderSection{
		{Title: "Scope", Text: "Design and build of the bridge — façade included."},
		{Title: "Method", Text: "Phased works."},
	}})
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(pdf, []byte("%PDF-")), "the built-in plain template renders PDF in process (§7.4.10 step 4)")
}
