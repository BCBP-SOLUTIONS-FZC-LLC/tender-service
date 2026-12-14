package procurement

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestCursorOfAnItemCarriesTheKeysOfItsKind(t *testing.T) {
	at, doc, pkg := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), uuid.New(), uuid.New()
	issue := WorkItem{Kind: KindProposedIssue, ReceivedAt: at, DocumentVersionID: doc, PackageID: pkg}
	closing := WorkItem{Kind: KindClosingPackage, OfferDueAt: &at, PackageID: pkg}

	assert.Equal(t, Cursor{Kind: KindProposedIssue, At: at, DocumentID: doc, PackageID: pkg}, issue.CursorOf())
	assert.Equal(t, Cursor{Kind: KindClosingPackage, At: at, PackageID: pkg}, closing.CursorOf())
	assert.True(t, issue.CursorOf().Valid())
	assert.True(t, closing.CursorOf().Valid())
}

func TestCursorValidRefusesMissingKeysAndUnknownKinds(t *testing.T) {
	at, id := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), uuid.New()
	for name, c := range map[string]Cursor{
		"no time":                  {Kind: KindClosingPackage, PackageID: id},
		"no package":               {Kind: KindClosingPackage, At: at},
		"an issue without a doc":   {Kind: KindProposedIssue, At: at, PackageID: id},
		"a closing with a doc":     {Kind: KindClosingPackage, At: at, PackageID: id, DocumentID: id},
		"a kind that is not known": {Kind: "other", At: at, PackageID: id, DocumentID: id},
	} {
		assert.False(t, c.Valid(), name)
	}
}
