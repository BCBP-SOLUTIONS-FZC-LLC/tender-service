package documents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

// §7.2.19 step 9: a replay reaches the version in whichever table holds it.
func TestEncryptionReplayResetsEitherKindOfVersion(t *testing.T) {
	tenant, version := uuid.New(), uuid.New()
	for name, c := range map[string]struct {
		first, second error
	}{
		"both reset":             {},
		"the document row fails": {first: assert.AnError},
		"the file row fails":     {second: assert.AnError},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, files := docmocks.NewMockEncryptionStore(ctrl), docmocks.NewMockFileStore(ctrl)
			store.EXPECT().ResetEncryption(gomock.Any(), tenant, version).Return(c.first)
			if c.first == nil {
				files.EXPECT().ResetEncryption(gomock.Any(), tenant, version).Return(c.second)
			}

			err := NewEncryptionReplay(store).WithFiles(files).Replay(context.Background(), tenant, version)

			if c.first != nil || c.second != nil {
				assert.ErrorIs(t, err, assert.AnError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
