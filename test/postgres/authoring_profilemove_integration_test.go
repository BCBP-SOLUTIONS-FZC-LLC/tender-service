//go:build integration

package postgres_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestProfileMoveAppliesTheSectionMoves(t *testing.T) {
	e := newReviewEnv(t)
	v8 := strings.Replace(assignmentProfile, `"version":"v7"`, `"version":"v8"`, 1)
	v8 = strings.Replace(v8, `{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare"],"mandatory":false,"dependencies":["scope"]}`,
		`{"entry_key":"risk","title":"Risk","position":2,"section_type":"compliance","tiers":["prepare"],"mandatory":true}`, 1)
	prof, err := profile.Parse([]byte(v8))
	require.NoError(t, err)
	e.profiles.EXPECT().Pinned(gomock.Any(), e.id.TenantID, "v8").Return(prof, nil).AnyTimes()

	got, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm", Fingerprint: "p"}, e.tender, e.deliverable, "v8", "New skeleton.", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, "v8", got.ProfileVersion)
	actions := map[string]string{}
	for _, m := range got.Moves {
		actions[*m.EntryKey] = m.Action
	}
	assert.Equal(t, "abandoned", actions["method"], "an empty Section whose entry is gone is abandoned (§7.3.14 step 6)")
	assert.Equal(t, "added", actions["risk"])
	assert.Equal(t, "kept", actions["scope"])
	assert.Contains(t, entryTypes(t, e.tender), "DeliverableProfileMoved")
	sections, err := e.reads.Sections(e.ctx, e.id, e.tender, e.deliverable, 0, 50)
	require.NoError(t, err)
	assert.Len(t, sections.Items, 3, "the added Section joins after the others")

	_, _, err = e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm2", Fingerprint: "p2"}, e.tender, e.deliverable, "v7", "back", e.recordVersion(t))
	assert.Equal(t, "PROFILE_VERSION_NOT_NEWER", codeName(t, err))
	same, _, err := e.svc.MoveProfile(e.ctx, e.id, &write.Key{Value: "pm3", Fingerprint: "p3"}, e.tender, e.deliverable, "v8", "same", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableNotStarted, same.State, "the pinned version answers with no change (§7.3.14 step 2)")
}
