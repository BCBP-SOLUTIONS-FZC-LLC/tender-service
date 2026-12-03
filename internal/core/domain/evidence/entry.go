// Package evidence holds the hash-chained evidence log entries of LLD §3.9.
package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ZeroHash is the prev_hash of a chain's first entry and the last_hash of a new head.
var ZeroHash = strings.Repeat("0", 64)

// OccurredAtLayout is the form of occurred_at in the hash input: UTC with the
// microsecond precision PostgreSQL stores.
const OccurredAtLayout = "2006-01-02T15:04:05.000000Z"

// Sentinel errors of the append.
var (
	ErrUnknownEntryType = errors.New("unknown evidence entry type")
	ErrShapeUndefined   = errors.New("evidence entry type has no payload shape")
	ErrUnknownField     = errors.New("payload field outside the entry type's shape")
	ErrInvalidEntry     = errors.New("invalid evidence entry")
)

// ActorKind is the kind of actor that wrote an entry.
type ActorKind string

// Actor kinds.
const (
	ActorPerson ActorKind = "person"
	ActorSystem ActorKind = "system"
)

// Actor is who wrote an entry. SubAtTime holds the automation principal's
// subject, or the marker tender-service/<job> of a scheduled job (§7.3.27).
// It is stored but outside the hash input.
type Actor struct {
	Kind      ActorKind
	SubjectID uuid.UUID
	SubAtTime string
}

// JobActor is the actor of an entry a scheduled job writes.
func JobActor(job string) Actor {
	return Actor{Kind: ActorSystem, SubAtTime: "tender-service/" + job}
}

// Text is the free text a person wrote with an entry, already encrypted
// under the tenant's erasure key (§3.9 Entry text).
type Text struct {
	AuthorSubjectID uuid.UUID
	SHA256          string
	Protected       string
}

// Draft is an entry before it is placed on its chain.
type Draft struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	ChainKey   uuid.UUID
	OccurredAt time.Time
	EntryType  string
	Actor      Actor
	Payload    map[string]any
	CausedBy   *uuid.UUID
	TraceID    string
	Text       *Text
}

// Head is the tip of a chain.
type Head struct {
	LastSeq  int64
	LastHash string
}

// Entry is a draft placed on its chain.
type Entry struct {
	Draft
	Seq      int64
	PrevHash string
	Hash     string
}

// Seal validates d against its entry type and places it after head.
func Seal(d Draft, head Head) (Entry, error) {
	if err := Validate(d); err != nil {
		return Entry{}, err
	}
	e := Entry{Draft: d, Seq: head.LastSeq + 1, PrevHash: head.LastHash}
	e.OccurredAt = d.OccurredAt.UTC().Truncate(time.Microsecond)
	h, err := e.ComputeHash()
	if err != nil {
		return Entry{}, err
	}
	e.Hash = h
	return e, nil
}

// Validate checks the identifiers, the entry type and the closed payload shape.
func Validate(d Draft) error {
	if d.ID == uuid.Nil || d.TenantID == uuid.Nil || d.ChainKey == uuid.Nil || d.OccurredAt.IsZero() {
		return fmt.Errorf("%w: id, tenant, chain key and time are required", ErrInvalidEntry)
	}
	if d.Actor.Kind != ActorPerson && d.Actor.Kind != ActorSystem {
		return fmt.Errorf("%w: actor kind %q", ErrInvalidEntry, d.Actor.Kind)
	}
	if d.Text != nil && d.Text.SHA256 == "" {
		return fmt.Errorf("%w: entry text without its hash", ErrInvalidEntry)
	}
	return checkShape(d.EntryType, d.Payload)
}

// ComputeHash returns the SHA-256 over the RFC 8785 serialization of the
// hash input of §3.9.
func (e Entry) ComputeHash() (string, error) {
	in := map[string]any{
		"tenant_id":          e.TenantID.String(),
		"chain_key":          e.ChainKey.String(),
		"seq":                e.Seq,
		"occurred_at":        e.OccurredAt.UTC().Format(OccurredAtLayout),
		"entry_type":         e.EntryType,
		"actor":              map[string]any{"kind": string(e.Actor.Kind), "subject_id": e.Actor.SubjectID.String()},
		"payload":            normalise(e.Payload),
		"caused_by_entry_id": nil,
		"prev_hash":          e.PrevHash,
	}
	if e.CausedBy != nil {
		in["caused_by_entry_id"] = e.CausedBy.String()
	}
	canon, err := Canonical(in)
	if err != nil {
		return "", fmt.Errorf("hash input: %w", err)
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:]), nil
}

// normalise turns the Go values a payload is built from into the JSON value
// space, so a payload hashes the same before and after a database round trip.
func normalise(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalise(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalise(val)
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, s := range t {
			out[i] = s
		}
		return out
	case []uuid.UUID:
		out := make([]any, len(t))
		for i, id := range t {
			out[i] = id.String()
		}
		return out
	case uuid.UUID:
		return t.String()
	case *uuid.UUID:
		if t == nil {
			return nil
		}
		return t.String()
	case int32:
		return int64(t)
	default:
		return v
	}
}

// HashText returns the SHA-256 of a text, the value its entry's payload carries.
func HashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
