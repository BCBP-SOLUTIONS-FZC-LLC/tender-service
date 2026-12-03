package postgres

import (
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// Converters between the domain's optional values and the pgx column types
// that sqlc generates for nullable columns. Money and decimal amounts travel
// as their decimal string, so no float ever touches them.

// UUIDs turns ids into the text array of a uuid[] parameter. In the pooler's
// simple-protocol mode pgx encodes a []string but not a []uuid.UUID, so each
// query casts the parameter with ::text[]::uuid[].
func UUIDs(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// Text is a nullable text column.
func Text(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

// FromText reads a nullable text column.
func FromText(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

// UUID is a nullable uuid column.
func UUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

// FromUUID reads a nullable uuid column.
func FromUUID(u pgtype.UUID) *uuid.UUID {
	if !u.Valid {
		return nil
	}
	id := uuid.UUID(u.Bytes)
	return &id
}

// Numeric is a nullable numeric column from its decimal string.
func Numeric(s *string) (pgtype.Numeric, error) {
	var n pgtype.Numeric
	if s == nil {
		return n, nil
	}
	err := n.Scan(*s)
	return n, err
}

// FromNumeric reads a nullable numeric column as a decimal string with two places.
func FromNumeric(n pgtype.Numeric) *string {
	if !n.Valid {
		return nil
	}
	f, err := n.Value()
	if err != nil || f == nil {
		return nil
	}
	s, ok := f.(string)
	if !ok {
		return nil
	}
	return &s
}

// Date is a nullable date column from YYYY-MM-DD.
func Date(s *string) (pgtype.Date, error) {
	if s == nil {
		return pgtype.Date{}, nil
	}
	t, err := time.Parse(time.DateOnly, *s)
	if err != nil {
		return pgtype.Date{}, err
	}
	return pgtype.Date{Time: t, Valid: true}, nil
}

// FromDate reads a nullable date column as YYYY-MM-DD.
func FromDate(d pgtype.Date) *string {
	if !d.Valid {
		return nil
	}
	s := d.Time.Format(time.DateOnly)
	return &s
}

// Int2 is a nullable smallint column.
func Int2(v *int) pgtype.Int2 {
	if v == nil {
		return pgtype.Int2{}
	}
	return pgtype.Int2{Int16: int16(*v), Valid: true} //nolint:gosec // validated to 0..100 by the domain
}

// FromInt2 reads a nullable smallint column.
func FromInt2(v pgtype.Int2) *int {
	if !v.Valid {
		return nil
	}
	i := int(v.Int16)
	return &i
}

// Timestamp is a nullable timestamptz column.
func Timestamp(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// FromTimestamp reads a nullable timestamptz column.
func FromTimestamp(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}
