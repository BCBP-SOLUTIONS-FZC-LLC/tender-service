package documents

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestReceivedEventCarriesTheOptionalFactsOnlyWhenTheVersionHasThem(t *testing.T) {
	tender, original, keyVersion, name := uuid.New(), uuid.New(), 4, "Site Plan.PDF"
	optional := []string{"tender_id", "data_key_version", "duplicate_of_version_id", "extension"}

	t.Run("a duplicate of a Tender with a data key and a named file", func(t *testing.T) {
		got := ReceivedEvent(Version{TenderID: &tender, DataKeyVersion: &keyVersion, DuplicateOfID: &original, Name: &name}, false)

		assert.Equal(t, tender, got["tender_id"])
		assert.Equal(t, keyVersion, got["data_key_version"])
		assert.Equal(t, original, got["duplicate_of_version_id"])
		assert.Equal(t, "pdf", got["extension"])
	})

	bare := "README"
	for label, v := range map[string]Version{"a name with no extension": {Name: &bare}, "no name": {}} {
		t.Run(label, func(t *testing.T) {
			got := ReceivedEvent(v, false)
			for _, key := range optional {
				assert.NotContains(t, got, key)
			}
		})
	}
}
