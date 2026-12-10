package write

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const entryTextTable = "evidence_entry_text"

// EntryText seals the free text of an evidence entry before its transaction
// (§8.1 rule 3). No fields means no text.
func EntryText(ctx context.Context, crypto port.Encrypter, id identity.Identity, entryID uuid.UUID, fields map[string]string) (*evidence.Text, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	plain, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	protected, err := crypto.Encrypt(ctx, id.TenantID, entryTextTable, entryID, plain)
	if err != nil {
		return nil, err
	}
	return &evidence.Text{AuthorSubjectID: id.UserID, SHA256: evidence.HashText(string(plain)), Protected: protected}, nil
}
