package transit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// keyEngine is a transit engine that holds one key and refuses its deletion until deletion is allowed, as Vault does.
type keyEngine struct {
	mu       sync.Mutex
	present  bool
	allowed  bool
	calls    []string
	failWith int
	keepKey  bool
}

func (e *keyEngine) server(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls = append(e.calls, r.Method+" "+r.URL.Path)
		assert.Equal(t, "dev-token", r.Header.Get("X-Vault-Token"))
		if e.failWith != 0 {
			w.WriteHeader(e.failWith)
			return
		}
		key := "/v1/transit/keys/" + name
		switch {
		case r.URL.Path == key && r.Method == http.MethodGet:
			if !e.present {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"name":"` + name + `"}}`))
		case r.URL.Path == key+"/config" && r.Method == http.MethodPost:
			var body map[string]bool
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			e.allowed = body["deletion_allowed"]
			_, _ = w.Write([]byte(`{"data":{}}`))
		case r.URL.Path == key && r.Method == http.MethodDelete:
			if !e.allowed {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			e.present = e.keepKey
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func keyClient(t *testing.T, e *keyEngine, tenant uuid.UUID) *Client {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("dev-token\n"), 0o600))
	srv := e.server(t, "erasure-"+tenant.String())
	return New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", TokenFile: tokenFile, Timeout: time.Second})
}

func TestKeyNameFollowsTheTemplate(t *testing.T) {
	tenant := uuid.New()
	c := New(peer.New("transit", "http://127.0.0.1:1", nil), Config{ErasureKeyTemplate: "erasure-{tenant_id}"})
	assert.Equal(t, "erasure-"+tenant.String(), c.KeyName(tenant))
}

func TestDeleteAllowsDeletionThenDeletesAndConfirms(t *testing.T) {
	tenant := uuid.New()
	e := &keyEngine{present: true}
	c := keyClient(t, e, tenant)

	require.NoError(t, c.Delete(context.Background(), tenant))

	assert.False(t, e.present)
	key := "/v1/transit/keys/erasure-" + tenant.String()
	assert.Equal(t, []string{"GET " + key, "POST " + key + "/config", "DELETE " + key, "GET " + key}, e.calls,
		"the key is read, allowed, deleted and read again to confirm")
}

func TestDeleteOfAnAbsentKeyIsDoneAndTouchesNothing(t *testing.T) {
	tenant := uuid.New()
	e := &keyEngine{}
	require.NoError(t, keyClient(t, e, tenant).Delete(context.Background(), tenant))
	assert.Len(t, e.calls, 1, "only the read")
}

func TestDeleteFailsWhenTheEngineStillHoldsTheKey(t *testing.T) {
	tenant := uuid.New()
	e := &keyEngine{present: true, keepKey: true}
	err := keyClient(t, e, tenant).Delete(context.Background(), tenant)
	require.Error(t, err)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}

func TestExistsAndDeleteFailWhenTheEngineIsDown(t *testing.T) {
	tenant := uuid.New()
	e := &keyEngine{present: true, failWith: http.StatusServiceUnavailable}
	c := keyClient(t, e, tenant)
	_, err := c.Exists(context.Background(), tenant)
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, c.Delete(context.Background(), tenant)))
}

func TestExistsReadsThePresenceOfTheKey(t *testing.T) {
	tenant := uuid.New()
	e := &keyEngine{present: true}
	c := keyClient(t, e, tenant)
	got, err := c.Exists(context.Background(), tenant)
	require.NoError(t, err)
	assert.True(t, got)
	e.present = false
	got, err = c.Exists(context.Background(), tenant)
	require.NoError(t, err)
	assert.False(t, got)
}

func TestKeyCallsFailWithoutAToken(t *testing.T) {
	c := New(peer.New("transit", "http://127.0.0.1:1", nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", Timeout: time.Second})
	c.login = func(context.Context) (string, time.Duration, error) { return "", 0, errors.New("no login") }
	_, err := c.Exists(context.Background(), uuid.New())
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err))
}

func TestDeleteFailsAtEachStepTheEngineRefuses(t *testing.T) {
	steps := []struct {
		name   string
		method string
		suffix string
	}{
		{"allowing the deletion", http.MethodPost, "/config"},
		{"deleting the key", http.MethodDelete, ""},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			tenant := uuid.New()
			key := "/v1/transit/keys/erasure-" + tenant.String()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == step.method && r.URL.Path == key+step.suffix {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`{"data":{}}`))
			}))
			defer srv.Close()
			tokenFile := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(tokenFile, []byte("t"), 0o600))
			c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", TokenFile: tokenFile, Timeout: time.Second})
			assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, c.Delete(context.Background(), tenant)))
		})
	}
}

func TestDeleteFailsWhenTheConfirmingReadFails(t *testing.T) {
	tenant := uuid.New()
	key := "/v1/transit/keys/erasure-" + tenant.String()
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads++
			if reads > 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		assert.Equal(t, key, strings.TrimSuffix(r.URL.Path, "/config"))
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("t"), 0o600))
	c := New(peer.New("transit", srv.URL, nil), Config{Mount: "transit", ErasureKeyTemplate: "erasure-{tenant_id}", TokenFile: tokenFile, Timeout: time.Second})
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, c.Delete(context.Background(), tenant)))
	assert.Equal(t, 3, reads, "the first read, then the confirming read and its one retry")
}
