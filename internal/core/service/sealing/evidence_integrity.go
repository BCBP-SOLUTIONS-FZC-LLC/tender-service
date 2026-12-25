package sealing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Kinds and reasons of tender_evidence_integrity_failures_total.
const (
	integrityKindSubmission = "submission"
	integrityKindArtifact   = "artifact"
	integrityMissing        = "missing"
	integrityMismatch       = "mismatch"
)

// integrityFailure counts, logs and answers a recorded sealed copy that is missing or fails its integrity check, which no
// retry clears.
func integrityFailure(m port.Metrics, log port.Logger, kind, reason string, recordID uuid.UUID, cause error) error {
	m.EvidenceIntegrityFailure(kind, reason)
	if log != nil {
		log.Error("a sealed copy failed its integrity check", map[string]any{"kind": kind, "reason": reason, "record_id": recordID, "error": cause.Error()})
	}
	return errcode.Wrap(errcode.EvidenceIntegrityFailed, "", cause)
}

// sealedCopy is a recorded sealed object a download opens: the kind of record, its row, the wrapped data key its object
// metadata carries and the hash of the opened bytes that the record keeps, when it keeps one.
type sealedCopy struct {
	kind     string
	table    string
	tenantID uuid.UUID
	rowID    uuid.UUID
	wrapped  string
	hash     string
}

// openSealedCopy decrypts the object with the data key its metadata wraps and checks the bytes against the recorded hash.
// An object with no wrapped key is missing it, ciphertext that fails authentication or a hash that differs is a mismatch,
// and a refusal of the key service is passed on.
func openSealedCopy(ctx context.Context, keys port.RecordKeys, m port.Metrics, log port.Logger, c sealedCopy, body []byte) ([]byte, error) {
	if c.wrapped == "" {
		return nil, integrityFailure(m, log, c.kind, integrityMissing, c.rowID, errors.New("the sealed object carries no wrapped data key"))
	}
	key, err := keys.UnwrapRecordsDataKey(ctx, c.tenantID, c.table, c.rowID, c.wrapped)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	plain, err := io.ReadAll(envelope.NewDecryptReader(key, envelope.PlainSize(int64(len(body))), bytes.NewReader(body)))
	if errors.Is(err, envelope.ErrTampered) {
		_ = port.CountTampered(m, err)
		return nil, integrityFailure(m, log, c.kind, integrityMismatch, c.rowID, err)
	}
	if err != nil {
		return nil, errcode.Wrap(errcode.EncryptionUnavailable, "", err)
	}
	if sum := sha256.Sum256(plain); c.hash != "" && hex.EncodeToString(sum[:]) != c.hash {
		return nil, integrityFailure(m, log, c.kind, integrityMismatch, c.rowID, errors.New("the sealed object differs from the hash the record keeps"))
	}
	return plain, nil
}
