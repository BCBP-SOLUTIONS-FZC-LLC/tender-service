package userprofile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

var image = []byte("png bytes")

type profileFake struct {
	status    int
	code      string
	url       string
	hash      string
	gotTenant string
	gotUser   string
}

// profileEnv serves the profile read over plain HTTP and the image over TLS, as the object store does.
func profileEnv(t *testing.T, f *profileFake, opts ...peer.Option) *Client {
	t.Helper()
	img := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sig/u1.png" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write(image)
	}))
	t.Cleanup(img.Close)
	host := strings.TrimPrefix(img.URL, "https://")
	sum := sha256.Sum256(image)
	if f.hash == "" {
		f.hash = hex.EncodeToString(sum[:])
	}
	if f.url == "" {
		f.url = img.URL + "/sig/u1.png?X-Amz-Signature=abc"
	}
	prof := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.gotTenant, f.gotUser = r.Header.Get("x-tenant-id"), r.Header.Get("x-user-id")
		if f.status != 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"code":"` + f.code + `"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"user_id": strings.TrimPrefix(r.URL.Path, "/api/v1/internal/users/"),
			"signature_url": f.url, "signature_image_hash": f.hash, "updated_at": time.Now().Format(time.RFC3339)})
	}))
	t.Cleanup(prof.Close)
	return New(peer.New("user_profile", prof.URL, nil, opts...), peer.New("signature_image", "https://"+host, img.Client().Transport), host,
		time.Second, time.Second)
}

func profileCode(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestSignatureReadAndFetch(t *testing.T) {
	f := &profileFake{}
	tenant, user := uuid.New(), uuid.New()
	got, hash, err := profileEnv(t, f).Signature(context.Background(), tenant, user)
	require.NoError(t, err)
	assert.Equal(t, image, got)
	sum := sha256.Sum256(image)
	assert.Equal(t, hex.EncodeToString(sum[:]), hash)
	assert.Equal(t, tenant.String(), f.gotTenant, "x-tenant-id is the approver's tenant (§16.5)")
	assert.Equal(t, "iam-system", f.gotUser, "the read carries the system-caller headers")
}

func TestSignatureRefusals(t *testing.T) {
	tests := []struct {
		name string
		fake profileFake
		want errcode.Code
	}{
		{name: "no signature", fake: profileFake{status: 404, code: "SIGNATURE_NOT_FOUND"}, want: errcode.SignatureMissing},
		{name: "no user", fake: profileFake{status: 404, code: "USER_NOT_FOUND"}, want: errcode.SignatureMissing},
		{name: "forbidden", fake: profileFake{status: 403, code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "profile down", fake: profileFake{status: 503}, want: errcode.UserProfileUnavailable},
		{name: "image hash differs", fake: profileFake{hash: strings.Repeat("0", 64)}, want: errcode.SignatureIntegrityFailed},
		{name: "plain http link", fake: profileFake{url: "http://elsewhere.invalid/sig/u1.png"}, want: errcode.SignatureIntegrityFailed},
		{name: "link to another host", fake: profileFake{url: "https://elsewhere.invalid/sig/u1.png"}, want: errcode.SignatureIntegrityFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fake
			_, _, err := profileEnv(t, &f).Signature(context.Background(), uuid.New(), uuid.New())
			assert.Equal(t, tt.want, profileCode(t, err), "§16.5")
			assert.NotContains(t, err.Error(), "X-Amz-Signature", "the link is never logged")
		})
	}
}

// A refusal §16.5 does not map answers 500 INTERNAL_ERROR and is counted. The mapped 403 answers the same and is not.
func TestSignatureCountsARefusalThatIsNotMapped(t *testing.T) {
	tests := []struct {
		name    string
		fake    profileFake
		counted string
	}{
		{name: "an unknown code", fake: profileFake{status: 422, code: "PROFILE_LOCKED"}, counted: "PROFILE_LOCKED"},
		{name: "403 is mapped", fake: profileFake{status: 403, code: "FORBIDDEN"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("user_profile", tt.counted)
			}
			f := tt.fake
			_, _, err := profileEnv(t, &f, peer.WithMetrics(m)).Signature(context.Background(), uuid.New(), uuid.New())
			assert.Equal(t, errcode.InternalError, profileCode(t, err))
		})
	}
}

func TestSignatureImageFetchFailureHidesTheLink(t *testing.T) {
	f := &profileFake{}
	c := profileEnv(t, f)
	f.url = strings.Replace(f.url, "/sig/u1.png", "/sig/expired.png", 1)
	_, _, err := c.Signature(context.Background(), uuid.New(), uuid.New())
	assert.Equal(t, errcode.UserProfileUnavailable, profileCode(t, err))
	assert.NotContains(t, err.Error(), "expired.png", "the link is never logged (§16.5 rule 1)")
}
