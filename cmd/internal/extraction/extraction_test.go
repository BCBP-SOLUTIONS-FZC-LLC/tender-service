package extraction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// refusing configures both peers to answer status with the code BAD_QUERY. A 400 is mapped by §16.12, so the profile
// test sends a 422.
func refusing(t *testing.T, status int) (*config.Config, *mocks.MockCache) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errorCode":"BAD_QUERY"}`))
	}))
	t.Cleanup(srv.Close)
	peer := config.Peer{BaseURL: srv.URL, Timeouts: map[string]time.Duration{"": time.Second}}
	cache := mocks.NewMockCache(gomock.NewController(t))
	cache.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, false)
	return &config.Config{Peers: map[string]config.Peer{"ENTITLEMENTS": peer, "DOMAIN_PROFILE": peer}}, cache
}

// Each client counts a refusal no mapping covers under its dependency name of LLD §13.1, and its cache request.
func TestEntitlementsClientCountsItsPeerAndItsCache(t *testing.T) {
	cfg, cache := refusing(t, http.StatusBadRequest)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("entitlements", "BAD_QUERY")
	m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss)

	_, err := Entitlements(cfg, cache, m).Get(context.Background(), uuid.New())
	assert.Error(t, err)
}

func TestProfilesClientCountsItsPeerAndItsCache(t *testing.T) {
	cfg, cache := refusing(t, http.StatusUnprocessableEntity)
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("domain-profile", "BAD_QUERY")
	m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss)
	m.EXPECT().ProfileResolution("origin", gomock.Any())

	_, err := Profiles(cfg, cache, m).Latest(context.Background(), uuid.New())
	assert.Error(t, err)
}
