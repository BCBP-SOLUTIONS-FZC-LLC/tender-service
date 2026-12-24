package lifecycle

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestNextStateFollowsTheMachineOfTheDepartureRecord(t *testing.T) {
	cases := []struct {
		current, status, to string
		moves               bool
	}{
		{"", TenantCancelled, DepartureWindowOpen, true},
		{DepartureClosed, TenantCancelled, DepartureWindowOpen, true},
		{DepartureWindowOpen, TenantCancelled, "", false},
		{DepartureExportReady, TenantCancelled, "", false},
		{DepartureDestroying, TenantCancelled, "", false},
		{DepartureWindowOpen, TenantActive, DepartureClosed, true},
		{DepartureExportReady, TenantTrial, DepartureClosed, true},
		{"", TenantActive, "", false},
		{DepartureClosed, TenantActive, "", false},
		{DepartureDestroying, TenantActive, "", false},
		{DepartureWindowOpen, "suspended", "", false},
		{"", "offboarded", "", false},
	}
	for _, c := range cases {
		to, cause, moves := NextState(c.current, c.status)
		assert.Equal(t, c.moves, moves, "%q on %q", c.status, c.current)
		assert.Equal(t, c.to, to, "%q on %q", c.status, c.current)
		assert.Equal(t, moves, cause != "", "a move names its cause")
	}
}

func TestStateAfterPurgeMovesEveryStateButAFinishedOne(t *testing.T) {
	for _, from := range []string{"", DepartureWindowOpen, DepartureExportReady, DepartureClosed} {
		to, ok := StateAfterPurge(from)
		assert.True(t, ok, from)
		assert.Equal(t, DepartureDestroying, to)
	}
	for _, from := range []string{DepartureDestroying, DepartureDestroyed} {
		_, ok := StateAfterPurge(from)
		assert.False(t, ok, "a repeated purge event moves nothing from %s", from)
	}
}

func TestExportNamesAreAClosedSet(t *testing.T) {
	assert.Equal(t, "part-0007.zip", PartNameOf(7))
	for _, name := range []string{"part-0001.zip", "part-9999.zip", ManifestName, ManifestSealName} {
		assert.True(t, IsExportFile(name), name)
	}
	for _, name := range []string{"", "part-1.zip", "part-0001.zip/../x", "../part-0001.zip", "part-0001.ZIP", "manifest.json.bak", "part-00001.zip"} {
		assert.False(t, IsExportFile(name), name)
	}
	tenant := uuid.New()
	assert.Equal(t, "tenants/"+tenant.String()+"/export/part-0001.zip", ExportObjectKey(tenant, PartNameOf(1)))
	assert.Equal(t, "tenants/"+tenant.String()+"/", TenantPrefix(tenant))
	assert.Equal(t, "tenants/"+tenant.String()+"/export/", ExportPrefix(tenant))
}

func TestDeparturePartLookupAndOffer(t *testing.T) {
	d := Departure{State: DepartureExportReady, ExportParts: []ExportPart{{PartName: "part-0001.zip", SizeBytes: 3, SHA256: "ab"}}}
	p, ok := d.Part("part-0001.zip")
	assert.True(t, ok)
	assert.EqualValues(t, 3, p.SizeBytes)
	_, ok = d.Part("part-0002.zip")
	assert.False(t, ok)
	assert.True(t, d.OfferedInInterface())
	assert.True(t, Departure{State: DepartureWindowOpen}.OfferedInInterface())
	for _, s := range []string{DepartureClosed, DepartureDestroying, DepartureDestroyed} {
		assert.False(t, Departure{State: s}.OfferedInInterface(), s)
	}
}

func TestLinkTokenIs256BitsAndOnlyItsHashIsKept(t *testing.T) {
	token, sha, err := NewLinkToken(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	assert.Len(t, token, 43)
	assert.True(t, ValidToken(token))
	assert.Equal(t, TokenSHA256(token), sha)
	assert.Len(t, sha, 64)
	_, _, err = NewLinkToken([]byte{1, 2})
	assert.Error(t, err)

	d := Departure{ExportTokenSHA256: sha}
	assert.True(t, d.TokenMatches(token))
	other, _, _ := NewLinkToken(bytes.Repeat([]byte{8}, 32))
	assert.False(t, d.TokenMatches(other))
	assert.False(t, Departure{}.TokenMatches(token), "no minted token matches nothing")
	for _, bad := range []string{"", "short", token + "A", "!!!!"} {
		assert.False(t, ValidToken(bad), bad)
	}
}

func TestServedRangeNamesTheBytesACallCarries(t *testing.T) {
	type span struct {
		start, end int64
		ok         bool
	}
	cases := map[string]span{
		"":                 {0, 99, true},
		"bytes=0-":         {0, 99, true},
		"bytes=0-9":        {0, 9, true},
		"bytes=0-9,20-29":  {0, 29, true},
		"bytes=100-":       {},
		"bytes=5-9":        {5, 9, true},
		"bytes=-10":        {90, 99, true},
		"bytes=-1000":      {0, 99, true},
		"bytes=50-1000":    {50, 99, true},
		"items=5-9":        {},
		"bytes=0-9,abc":    {},
		"bytes=0-9,9-5":    {},
		"bytes=":           {0, 99, true},
		"bytes= 10 - 19":   {10, 19, true},
		"bytes=100-,0-9":   {0, 9, true},
		"bytes=-0,0-9":     {0, 9, true},
		"bytes=x-y":        {},
		"bytes=-x":         {},
		"bytes=nodash":     {},
		"bytes=9-5":        {},
		"bytes=10-19,0-5":  {0, 19, true},
		"bytes=0-9, 20-29": {0, 29, true},
		"bytes=0-99,0-99":  {0, 99, true},
		"bytes=-0":         {},
	}
	for header, want := range cases {
		start, end, ok := ServedRange(header, 100)
		assert.Equal(t, want, span{start, end, ok}, header)
	}
	start, end, ok := ServedRange("bytes="+string(bytes.Repeat([]byte("0-0,"), maxServedRanges))+"0-0", 100)
	assert.Equal(t, span{0, 99, true}, span{start, end, ok}, "more ranges than net/http honours")
	_, _, ok = ServedRange("", 0)
	assert.False(t, ok, "an empty body has no byte to serve")
}

func TestDepartureLinkExpiry(t *testing.T) {
	opened := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	ready := opened.Add(time.Hour)
	end, ok := Departure{WindowOpenedAt: &opened, ExportReadyAt: &ready}.LinkExpiresAt(48 * time.Hour)
	assert.True(t, ok)
	assert.Equal(t, opened.Add(48*time.Hour), end, "counted from the window's opening")
	end, ok = Departure{ExportReadyAt: &ready}.LinkExpiresAt(48 * time.Hour)
	assert.True(t, ok)
	assert.Equal(t, ready.Add(48*time.Hour), end, "counted from the export when the opening is unknown")
	_, ok = Departure{}.LinkExpiresAt(time.Hour)
	assert.False(t, ok)
}

func TestDepartureFactsAndEvents(t *testing.T) {
	assert.Equal(t, map[string]any{"from_state": "a", "to_state": "b", "cause": "c"}, DepartureMovedFacts("a", "b", "c"))
	require.NoError(t, evidence.Validate(evidence.Draft{
		ID: uuid.New(), TenantID: uuid.New(), ChainKey: uuid.New(), OccurredAt: time.Now(), EntryType: EntryTenantDepartureMoved,
		Actor: evidence.JobActor("departure"), Payload: DepartureMovedFacts(DepartureWindowOpen, DepartureExportReady, CauseExportBuilt),
	}), "the entry has a registered shape")

	id := uuid.New()
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	ready := ExportReadyEvent(id, at, 3)
	assert.Equal(t, map[string]any{"export_id": id, "expires_at": at.UTC(), "part_count": 3}, ready)
	assert.NotContains(t, ready, "link")
	assert.NotContains(t, ready, "token")
	assert.Equal(t, map[string]any{"export_id": id, "part_name": "p", "channel": ChannelInterface, "range_start": int64(5), "range_end": int64(9)}, ExportDownloadedEvent(id, "p", ChannelInterface, 5, 9))
	row := KeyDestruction{ID: id, Purpose: KeyPurposeDocuments, KeyName: "k", Reason: ReasonTenantDeparture, AuthorizedBy: id, ApprovedAt: at}
	assert.Equal(t, map[string]any{"key_destruction_id": id, "key_purpose": KeyPurposeDocuments, "key_name": "k", "reason": ReasonTenantDeparture,
		"authorized_by_event_id": id, "approved_at": at.UTC()}, KeyDestructionAuthorizedEvent(row))
	assert.Equal(t, map[string]any{"key_destruction_id": id, "key_purpose": KeyPurposeDocuments, "key_name": "k", "reason": ReasonTenantDeparture,
		"authorized_by_event_id": id, "destroyed_at": at.UTC()}, KeyDestroyedRowEvent(row, at))
}

func TestKeyOutcomeNamesTheRegisterResult(t *testing.T) {
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := map[string]struct {
		o       KeyOutcome
		reached bool
		result  string
	}{
		"a key confirmed absent":       {KeyOutcome{ConfirmedAt: at}, true, KeyResultConfirmed},
		"a key that was already gone":  {KeyOutcome{ConfirmedAt: at, AlreadyAbsent: true}, true, KeyResultAlreadyAbsent},
		"a key whose attempt failed":   {KeyOutcome{Err: assert.AnError}, true, KeyResultFailed},
		"a key the call did not reach": {KeyOutcome{}, false, KeyResultConfirmed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.reached, c.o.Reached())
			if c.reached {
				assert.Equal(t, c.result, c.o.Result())
			}
		})
	}
}
