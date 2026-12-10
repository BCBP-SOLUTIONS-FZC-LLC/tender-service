package idempotency

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFingerprint(t *testing.T) {
	base := Fingerprint("POST", "/api/v1/tenders", "u1", []byte(`{"a":1}`))
	assert.Len(t, base, 64)
	tests := []struct {
		name  string
		other string
	}{
		{name: "method", other: Fingerprint("PUT", "/api/v1/tenders", "u1", []byte(`{"a":1}`))},
		{name: "route", other: Fingerprint("POST", "/api/v1/tender", "u1", []byte(`{"a":1}`))},
		{name: "user", other: Fingerprint("POST", "/api/v1/tenders", "u2", []byte(`{"a":1}`))},
		{name: "body", other: Fingerprint("POST", "/api/v1/tenders", "u1", []byte(`{"a":2}`))},
		{name: "parts do not run together", other: Fingerprint("POST", "/api/v1/tendersu", "1", []byte(`{"a":1}`))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEqual(t, base, tt.other)
		})
	}
	assert.Equal(t, base, Fingerprint("POST", "/api/v1/tenders", "u1", []byte(`{"a":1}`)))
}

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	later, earlier := now.Add(time.Minute), now.Add(-time.Minute)
	tests := []struct {
		name string
		rec  Record
		fp   string
		want Outcome
	}{
		{name: "another body reuses the key", rec: Record{Fingerprint: "a", Result: &Result{Status: 201}}, fp: "b", want: Reused},
		{name: "completed key replays", rec: Record{Fingerprint: "a", Result: &Result{Status: 201}}, fp: "a", want: Replay},
		{name: "completed conflict replays too", rec: Record{Fingerprint: "a", Result: &Result{Status: 409}}, fp: "a", want: Replay},
		{name: "live lease is in flight", rec: Record{Fingerprint: "a", LeaseUntil: &later}, fp: "a", want: InFlight},
		{name: "passed lease is taken over", rec: Record{Fingerprint: "a", LeaseUntil: &earlier}, fp: "a", want: TakeOver},
		{name: "lease ending now is taken over", rec: Record{Fingerprint: "a", LeaseUntil: &now}, fp: "a", want: TakeOver},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Decide(tt.rec, tt.fp, now))
		})
	}
}
