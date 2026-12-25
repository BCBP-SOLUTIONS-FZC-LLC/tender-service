package objectstore

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type statusEndpoint struct {
	status int
	paths  []string
}

func (e *statusEndpoint) Do(r *http.Request) (*http.Response, error) {
	e.paths = append(e.paths, r.Method+" "+r.URL.Path)
	return &http.Response{StatusCode: e.status, Status: http.StatusText(e.status), Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}, nil
}

// LLD §7.2.22 step 3: a bucket that is missing or refuses the call is never taken for a missing object.
func TestStoreCheckBucket(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusForbidden} {
		endpoint := &statusEndpoint{status: status}
		store := New(s3.New(s3.Options{
			Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true, HTTPClient: endpoint,
			Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""), Retryer: aws.NopRetryer{},
		}), Config{DocumentBucket: "documents", CallTimeout: time.Minute})

		err := store.CheckBucket(context.Background())

		require.Equal(t, []string{"HEAD /documents"}, endpoint.paths, "status %d", status)
		if status == http.StatusOK {
			assert.NoError(t, err)
			continue
		}
		assert.NotErrorIs(t, err, port.ErrObjectMissing, "status %d", status)
		assert.ErrorIs(t, err, errcode.New(errcode.ObjectStoreUnavailable, ""), "status %d", status)
	}
}
