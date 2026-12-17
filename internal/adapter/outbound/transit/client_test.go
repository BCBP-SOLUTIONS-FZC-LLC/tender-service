package transit

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// fakeTransit "encrypts" by base64-encoding plaintext and context together, so a round trip checks both.
func fakeTransit(t *testing.T, logins *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/kubernetes/login" {
			*logins++
			_, _ = w.Write([]byte(`{"auth":{"client_token":"k8s-token","lease_duration":3600}}`))
			return
		}
		assert.NotEmpty(t, r.Header.Get("X-Vault-Token"))
		assert.Empty(t, r.Header.Get("x-user-id"), "transit gets the workload identity only")
		var body map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		switch {
		case strings.HasSuffix(r.URL.Path, "/encrypt/erasure-"+tenantFromPath(r.URL.Path)):
			var pt, ctx string
			_ = json.Unmarshal(body["plaintext"], &pt)
			_ = json.Unmarshal(body["context"], &ctx)
			_, _ = w.Write([]byte(`{"data":{"ciphertext":"vault:v1:` + pt + `.` + ctx + `"}}`))
		case strings.Contains(r.URL.Path, "/datakey/plaintext/"):
			var ctx string
			_ = json.Unmarshal(body["context"], &ctx)
			_, _ = w.Write([]byte(`{"data":{"plaintext":"` + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")) + `","ciphertext":"vault:v3:wrapped.` + ctx + `"}}`))
		case strings.Contains(r.URL.Path, "/decrypt/") && body["ciphertext"] != nil:
			var ct, ctx string
			_ = json.Unmarshal(body["ciphertext"], &ct)
			_ = json.Unmarshal(body["context"], &ctx)
			if !strings.HasSuffix(ct, "."+ctx) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"plaintext":"` + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")) + `"}}`))
		case strings.Contains(r.URL.Path, "/decrypt/"):
			var in []struct{ Ciphertext, Context string }
			_ = json.Unmarshal(body["batch_input"], &in)
			var out []map[string]string
			for _, it := range in {
				pt, ctx, _ := strings.Cut(strings.TrimPrefix(it.Ciphertext, "vault:v1:"), ".")
				if ctx != it.Context {
					out = append(out, map[string]string{"error": "context mismatch"})
					continue
				}
				out = append(out, map[string]string{"plaintext": pt})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"batch_results": out}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func tenantFromPath(p string) string {
	i := strings.LastIndex(p, "erasure-")
	return p[i+len("erasure-"):]
}

func TestRoundTripWithTokenFile(t *testing.T) {
	logins := 0
	srv := fakeTransit(t, &logins)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("dev-root-token\n"), 0o600))
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", TokenFile: tokenFile, Timeout: time.Second})

	tenant, row := uuid.New(), uuid.New()
	ct, err := c.Encrypt(context.Background(), tenant, "evidence_entry_text", row, []byte("the reason"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(ct, "vault:v1:"))

	out, err := c.Decrypt(context.Background(), tenant, []port.Protected{{Table: "evidence_entry_text", RowID: row, Ciphertext: ct}})
	require.NoError(t, err)
	assert.Equal(t, "the reason", string(out[0]))

	_, err = c.Decrypt(context.Background(), tenant, []port.Protected{{Table: "evidence_entry_text", RowID: uuid.New(), Ciphertext: ct}})
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "a token bound to another row does not decrypt (§16.16 rule 2)")

	none, err := c.Decrypt(context.Background(), tenant, nil)
	require.NoError(t, err)
	assert.Nil(t, none)
}

func TestKubernetesLoginIsReusedUntilRenewal(t *testing.T) {
	logins := 0
	srv := fakeTransit(t, &logins)
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", Timeout: time.Second})
	now := time.Now()
	c.now = func() time.Time { return now }
	c.login = func(ctx context.Context) (string, time.Duration, error) {
		logins++
		return "k8s-token", time.Hour, nil
	}
	for range 3 {
		_, err := c.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
		require.NoError(t, err)
	}
	assert.Equal(t, 1, logins)
	now = now.Add(41 * time.Minute)
	_, err := c.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 2, logins, "the token is renewed after two thirds of its lease")
}

func TestUnwrapDataKeyReusesTheLoginUntilTwoThirdsOfItsLease(t *testing.T) {
	logins := 0
	srv := fakeTransit(t, &logins)
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", Timeout: time.Second})
	now := time.Now()
	c.now = func() time.Time { return now }
	c.login = func(context.Context) (string, time.Duration, error) {
		logins++
		return "k8s-token", time.Hour, nil
	}
	tenant, row := uuid.New(), uuid.New()
	wrapped, _, err := c.WrapDataKey(context.Background(), tenant, "document_version", row, []byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	require.Equal(t, 1, logins)

	cases := []struct {
		name    string
		advance time.Duration
		logins  int
	}{
		{name: "within the lease", advance: 39 * time.Minute, logins: 1},
		{name: "after two thirds of the lease", advance: 2 * time.Minute, logins: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now = now.Add(tc.advance)
			key, err := c.UnwrapDataKey(context.Background(), tenant, "document_version", row, wrapped)
			require.NoError(t, err)
			assert.Len(t, key, 32)
			assert.Equal(t, tc.logins, logins)
		})
	}
}

func TestFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("t"), 0o600))
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", TokenFile: tokenFile, Timeout: time.Second})
	_, err := c.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "§16.16 rule 5")

	missing := New(peer.New("transit", srv.URL, nil), Config{TokenFile: filepath.Join(t.TempDir(), "absent"), Timeout: time.Second})
	_, err = missing.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))

	k8s := New(peer.New("transit", srv.URL, nil), Config{Timeout: time.Second})
	_, err = k8s.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "no service account token outside a pod")
}

func TestDecryptRefusals(t *testing.T) {
	items := []port.Protected{{Table: "t", RowID: uuid.New(), Ciphertext: "vault:v1:a"}, {Table: "t", RowID: uuid.New(), Ciphertext: "vault:v1:b"}}
	answering := func(status int, body string) *Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second})
		c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
		return c
	}
	for name, c := range map[string]*Client{
		"transit down":             answering(http.StatusServiceUnavailable, ""),
		"fewer results than items": answering(http.StatusOK, `{"data":{"batch_results":[{"plaintext":"AAAA"}]}}`),
		"plaintext not base64":     answering(http.StatusOK, `{"data":{"batch_results":[{"plaintext":"AAAA"},{"plaintext":"!!"}]}}`),
		"an item transit refused":  answering(http.StatusOK, `{"data":{"batch_results":[{"plaintext":"AAAA"},{"error":"bad context"}]}}`),
	} {
		out, err := c.Decrypt(context.Background(), uuid.New(), items)
		assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), name)
		assert.Nil(t, out, name)
	}
}

// The bodies are the engine's refusals: a decrypt of a key that is gone, of a token that fails authentication, of a
// derived key sent no context, and the refusals of an unrelated cause. A refusal carries no error code, so the text
// decides.
func TestDecryptReason(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"a key that is gone", 400, `{"errors":["encryption key not found"]}`, reasonKeyMissing},
		{"a token that fails authentication", 400, `{"errors":["cipher: message authentication failed"]}`, reasonContextMismatch},
		{"authentication without the cipher prefix", 400, `{"errors":["message authentication failed"]}`, reasonContextMismatch},
		{"no context for a derived key", 400, `{"errors":["missing 'context' for key derivation; the key was created using a derived key, which means additional, per-request information must be included in order to perform operations with the key"]}`, reasonContextMismatch},
		{"a context that is not base64", 400, `{"errors":["illegal base64 data at input byte 0"]}`, reasonContextMismatch},
		{"a key version that policy refuses", 400, `{"errors":["ciphertext or signature version is disallowed by policy (too old)"]}`, reasonUnavailable},
		{"a policy that denies the role", 403, `{"errors":["1 error occurred:\n\t* permission denied\n\n"]}`, reasonUnavailable},
		{"a refusal that is not 400 and names a missing key", 404, `{"errors":["encryption key not found"]}`, reasonUnavailable},
		{"a body that is not the engine's", 400, `<html>bad gateway</html>`, reasonUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &peer.StatusError{Peer: "openbao", Status: tt.status, Body: []byte(tt.body)}
			assert.Equal(t, tt.want, decryptReason(err))
		})
	}
	assert.Equal(t, reasonUnavailable, decryptReason(peer.ErrUnavailable), "an outage or a timeout")
	assert.Equal(t, reasonKeyMissing, reasonOfText("encryption key not found"), "the text of a batch item")
	assert.Equal(t, reasonUnavailable, reasonOfText(""))
}

// A failed decrypt is counted once by its reason and still answers 503 ENCRYPTION_UNAVAILABLE (§16.16 rule 5).
func TestFailedDecryptsAreCountedByReason(t *testing.T) {
	item := []port.Protected{{Table: "t", RowID: uuid.New(), Ciphertext: "vault:v1:a"}}
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"a batch refused whole, key gone", 400, `{"errors":["encryption key not found"]}`, reasonKeyMissing},
		{"an item that fails authentication", 200, `{"data":{"batch_results":[{"error":"cipher: message authentication failed"}]}}`, reasonContextMismatch},
		{"an item of another cause", 200, `{"data":{"batch_results":[{"error":"internal error"}]}}`, reasonUnavailable},
		{"fewer results than items", 200, `{"data":{"batch_results":[]}}`, reasonUnavailable},
		{"plaintext that is not base64", 200, `{"data":{"batch_results":[{"plaintext":"!!"}]}}`, reasonUnavailable},
		{"transit down", 503, ``, reasonUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().DecryptFailure(tt.want)
			c := New(peer.New("openbao", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second}).WithMetrics(m)
			c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }

			_, err := c.Decrypt(context.Background(), uuid.New(), item)
			assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
		})
	}
}

func TestFailedUnwrapIsCountedByReason(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"a key that is gone", 400, `{"errors":["encryption key not found"]}`, reasonKeyMissing},
		{"a wrapped key of another row", 400, `{"errors":["cipher: message authentication failed"]}`, reasonContextMismatch},
		{"transit down", 503, ``, reasonUnavailable},
		{"plaintext that is not base64", 200, `{"data":{"plaintext":"!!"}}`, reasonUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			m.EXPECT().DecryptFailure(tt.want)
			c := New(peer.New("openbao", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second}).WithMetrics(m)
			c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }

			_, err := c.UnwrapDataKey(context.Background(), uuid.New(), "t", uuid.New(), "vault:v1:x")
			assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
		})
	}
}

func TestEncryptFailuresAreNotDecryptFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["encryption key not found"]}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	c := New(peer.New("openbao", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second}).WithMetrics(m)
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }

	_, err := c.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}

func codeOf(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestDataKeyRoundTrip(t *testing.T) {
	logins := 0
	srv := fakeTransit(t, &logins)
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }

	tenant, row := uuid.New(), uuid.New()
	plain, wrapped, version, err := c.DataKey(context.Background(), tenant, "document_version", row)
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef0123456789abcdef", string(plain))
	assert.Equal(t, 3, version)
	assert.True(t, strings.HasPrefix(wrapped, "vault:v3:"))

	got, err := c.UnwrapDataKey(context.Background(), tenant, "document_version", row, wrapped)
	require.NoError(t, err)
	assert.Equal(t, plain, got)

	_, err = c.UnwrapDataKey(context.Background(), tenant, "document_version", uuid.New(), wrapped)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "a wrapped key opens for its own row only (§16.16 rule 2)")
}

func TestWrapDataKeyBindsTheKeyToTheNewRow(t *testing.T) {
	logins := 0
	srv := fakeTransit(t, &logins)
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }

	tenant, source, copied := uuid.New(), uuid.New(), uuid.New()
	plain, wrappedForSource, _, err := c.DataKey(context.Background(), tenant, "document_version", source)
	require.NoError(t, err)

	wrapped, version, err := c.WrapDataKey(context.Background(), tenant, "document_version", copied, plain)
	require.NoError(t, err)
	assert.Equal(t, 1, version, "the key version is read from the ciphertext")
	got, err := c.UnwrapDataKey(context.Background(), tenant, "document_version", copied, wrapped)
	require.NoError(t, err)
	assert.Equal(t, plain, got)
	_, err = c.UnwrapDataKey(context.Background(), tenant, "document_version", copied, wrappedForSource)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "the key wrapped for the source does not open for the copy")
}

func TestWrapDataKeyRefusesCiphertextWithoutAKeyVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"ciphertext":"garbage"}}`))
	}))
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
	_, _, err := c.WrapDataKey(context.Background(), uuid.New(), "t", uuid.New(), []byte("key"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}

func TestDataKeyFailures(t *testing.T) {
	bad := func(body string) *Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		t.Cleanup(srv.Close)
		c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second})
		c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
		return c
	}
	ctx, id := context.Background(), uuid.New()

	_, _, _, err := bad(`{"data":{"plaintext":"!!","ciphertext":"vault:v1:x"}}`).DataKey(ctx, id, "t", id)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
	_, _, _, err = bad(`{"data":{"plaintext":"AAAA","ciphertext":"garbage"}}`).DataKey(ctx, id, "t", id)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
	_, err = bad(`{"data":{"plaintext":"!!"}}`).UnwrapDataKey(ctx, id, "t", id, "vault:v1:x")
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer down.Close()
	c := New(peer.New("transit", down.URL, nil), Config{Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
	_, _, _, err = c.DataKey(ctx, id, "t", id)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
	_, err = c.UnwrapDataKey(ctx, id, "t", id, "vault:v1:x")
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}

func TestKubernetesLoginExchangesTheServiceAccountToken(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/auth/kubernetes/login" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"auth":{"client_token":"k8s-token","lease_duration":3600}}`))
	}))
	defer srv.Close()
	jwt := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwt, []byte("service-account-jwt\n"), 0o600))
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", AuthRole: "tender-service", Timeout: time.Second})
	c.saToken = jwt

	token, ttl, err := c.kubernetesLogin(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "k8s-token", token)
	assert.Equal(t, time.Hour, ttl)
	assert.Equal(t, map[string]string{"role": "tender-service", "jwt": "service-account-jwt"}, got)
}

func TestKubernetesLoginFailures(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer refuse.Close()
	jwt := filepath.Join(t.TempDir(), "jwt")
	require.NoError(t, os.WriteFile(jwt, []byte("jwt"), 0o600))

	c := New(peer.New("transit", refuse.URL, nil), Config{Mount: "transit", Timeout: time.Second})
	c.saToken = filepath.Join(t.TempDir(), "absent")
	_, _, err := c.kubernetesLogin(context.Background())
	assert.ErrorContains(t, err, "read service account token")

	c.saToken = jwt
	_, _, err = c.kubernetesLogin(context.Background())
	assert.ErrorContains(t, err, "transit login")
	_, err = c.Encrypt(context.Background(), uuid.New(), "t", uuid.New(), []byte("x"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "a refused login is an unavailable key service")
}

func TestWrapDataKeyFailsWhenTheEncryptFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "k", Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "t", time.Hour, nil }
	_, _, err := c.WrapDataKey(context.Background(), uuid.New(), "t", uuid.New(), []byte("key"))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}
