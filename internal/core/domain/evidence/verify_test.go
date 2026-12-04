package evidence

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedChain seals n entries of one chain and returns them as the rows verification reads.
func storedChain(t *testing.T, n int) []Stored {
	t.Helper()
	head := Head{LastHash: ZeroHash}
	var rows []Stored
	for i := range n {
		d := goldenDraft()
		d.ID = uuid.New()
		d.OccurredAt = d.OccurredAt.Add(time.Duration(i) * time.Second)
		e, err := Seal(d, head)
		require.NoError(t, err)
		payload, err := json.Marshal(e.Payload)
		require.NoError(t, err)
		rows = append(rows, Stored{
			Seq: e.Seq, OccurredAt: e.OccurredAt, EntryType: e.EntryType, Actor: e.Actor, Payload: payload,
			PrevHash: e.PrevHash, Hash: e.Hash,
		})
		head = Head{LastSeq: e.Seq, LastHash: e.Hash}
	}
	return rows
}

func verify(rows []Stored, head Head) Verdict {
	v := NewVerifier(goldenTenant, goldenChain, head)
	for _, r := range rows {
		v.Add(r)
	}
	return v.Done()
}

func TestVerifierAcceptsAnIntactChain(t *testing.T) {
	rows := storedChain(t, 3)
	last := rows[2]
	assert.Equal(t, Verdict{Result: ResultIntact}, verify(rows, Head{LastSeq: 3, LastHash: last.Hash}))
}

func TestVerifierAcceptsAChainWithNoEntries(t *testing.T) {
	assert.Equal(t, Verdict{Result: ResultIntact}, verify(nil, Head{LastHash: ZeroHash}))
}

func TestVerifierAcceptsEntriesAppendedAfterTheHeadWasRead(t *testing.T) {
	rows := storedChain(t, 3)
	assert.Equal(t, Verdict{Result: ResultIntact}, verify(rows, Head{LastSeq: 2, LastHash: rows[1].Hash}),
		"entries past the head are appends that followed its read")
}

func TestVerifierReportsTheFirstBadSequence(t *testing.T) {
	tamperPayload := func(rows []Stored) { rows[1].Payload = json.RawMessage(`{"to_state":"forged"}`) }
	tamperHash := func(rows []Stored) { rows[1].Hash = ZeroHash }
	tamperPrev := func(rows []Stored) { rows[2].PrevHash = ZeroHash }
	gap := func(rows []Stored) { rows[1].Seq = 5 }
	unreadable := func(rows []Stored) { rows[1].Payload = json.RawMessage(`not json`) }
	for name, c := range map[string]struct {
		tamper func([]Stored)
		want   int64
	}{
		"payload changed":    {tamperPayload, 2},
		"hash replaced":      {tamperHash, 2},
		"prev hash replaced": {tamperPrev, 3},
		"seq skipped":        {gap, 2},
		"payload unreadable": {unreadable, 2},
	} {
		rows := storedChain(t, 3)
		head := Head{LastSeq: 3, LastHash: rows[2].Hash}
		c.tamper(rows)
		assert.Equal(t, Verdict{Result: ResultBroken, FirstBadSeq: c.want}, verify(rows, head), name)
	}
}

func TestVerifierReportsTheFirstBreakOnly(t *testing.T) {
	rows := storedChain(t, 4)
	head := Head{LastSeq: 4, LastHash: rows[3].Hash}
	rows[1].Hash, rows[3].Hash = ZeroHash, ZeroHash
	assert.Equal(t, Verdict{Result: ResultBroken, FirstBadSeq: 2}, verify(rows, head))
}

func TestVerifierChecksTheHeadAgainstTheLog(t *testing.T) {
	rows := storedChain(t, 3)
	for name, c := range map[string]struct {
		head Head
		want int64
	}{
		"head hash differs at its sequence":   {Head{LastSeq: 3, LastHash: ZeroHash}, 3},
		"head names an entry the log lacks":   {Head{LastSeq: 4, LastHash: rows[2].Hash}, 4},
		"head hash differs on an empty chain": {Head{LastSeq: 0, LastHash: rows[0].Hash}, 1},
	} {
		in := rows
		if name == "head hash differs on an empty chain" {
			in = nil
		}
		assert.Equal(t, Verdict{Result: ResultBroken, FirstBadSeq: c.want}, verify(in, c.head), name)
	}
}

func TestVerifierTracksTheLastEntry(t *testing.T) {
	rows := storedChain(t, 2)
	v := NewVerifier(goldenTenant, goldenChain, Head{LastHash: ZeroHash})
	assert.Zero(t, v.LastSeq())
	for _, r := range rows {
		assert.True(t, v.Add(r))
	}
	assert.Equal(t, int64(2), v.LastSeq())

	rows[1].Hash = ZeroHash
	broken := NewVerifier(goldenTenant, goldenChain, Head{LastHash: ZeroHash})
	assert.True(t, broken.Add(rows[0]))
	assert.False(t, broken.Add(rows[1]))
	assert.False(t, broken.Add(rows[0]), "an entry after the break is ignored")
	assert.Equal(t, int64(1), broken.LastSeq())
}
