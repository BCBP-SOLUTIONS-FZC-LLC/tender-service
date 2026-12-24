package objectstore

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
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

const readPartBytes = 8 << 20

// farApart are ceilings hours apart, so the deadline a request carries names the one it runs under.
var farApart = SealedLimits{Put: time.Hour, PutPerPart: 10 * time.Hour, Read: 100 * time.Hour}

type sealedCall struct {
	method, span string
	budget       time.Duration
}

// sealedEndpoint answers for one object and records the deadline each request carries, counted from start.
type sealedEndpoint struct {
	mu      sync.Mutex
	start   time.Time
	object  []byte
	failing map[string]int // by Range header: how many more requests for it answer 500
	calls   []sealedCall
}

func (e *sealedEndpoint) Do(r *http.Request) (*http.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	span := r.Header.Get("Range")
	deadline, _ := r.Context().Deadline()
	e.calls = append(e.calls, sealedCall{method: r.Method, span: span, budget: deadline.Sub(e.start)})
	answer := func(status int, header http.Header, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
	failure := func(status int, code string) (*http.Response, error) {
		return answer(status, http.Header{"Content-Type": {"application/xml"}}, []byte("<Error><Code>"+code+"</Code></Error>"))
	}
	if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
		return answer(http.StatusOK, http.Header{"Content-Type": {"application/xml"}},
			[]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}
	if e.failing[span] > 0 {
		e.failing[span]--
		return failure(http.StatusInternalServerError, "InternalError")
	}
	header := http.Header{"X-Amz-Meta-Wrapped-Data-Key": {"w"}}
	if r.Method != http.MethodGet || span == "" {
		return answer(http.StatusOK, header, e.object)
	}
	from, to, _ := strings.Cut(strings.TrimPrefix(span, "bytes="), "-")
	first, _ := strconv.Atoi(from)
	last, _ := strconv.Atoi(to)
	if first >= len(e.object) {
		return failure(http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
	}
	last = min(last, len(e.object)-1)
	header.Set("Content-Range", "bytes "+strconv.Itoa(first)+"-"+strconv.Itoa(last)+"/"+strconv.Itoa(len(e.object)))
	return answer(http.StatusPartialContent, header, e.object[first:last+1])
}

func sealedOn(endpoint *sealedEndpoint) *Sealed {
	endpoint.start = time.Now()
	return NewSealed(s3.New(s3.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true, HTTPClient: endpoint,
		Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""),
	}), "artifacts", farApart)
}

// under asserts that the call ran under the ceiling: the margin is far below the hours between the ceilings.
func under(t *testing.T, want time.Duration, call sealedCall) {
	t.Helper()
	assert.GreaterOrEqual(t, call.budget, want, "%s %s", call.method, call.span)
	assert.Less(t, call.budget, want+30*time.Minute, "%s %s", call.method, call.span)
}

func spans(calls []sealedCall) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.span
	}
	return out
}

func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func TestSealedReadTakesEachPartUnderTheReadCeiling(t *testing.T) {
	endpoint := &sealedEndpoint{object: patterned(2*readPartBytes + 5)}
	body, meta, err := sealedOn(endpoint).GetSealed(context.Background(), "tenants/t/artifacts/a/native")

	require.NoError(t, err)
	assert.True(t, bytes.Equal(endpoint.object, body), "the parts join into the object")
	assert.Equal(t, "w", meta["wrapped-data-key"])
	assert.Equal(t, []string{"bytes=0-8388607", "bytes=8388608-16777215", "bytes=16777216-25165823"}, spans(endpoint.calls))
	for _, c := range endpoint.calls {
		under(t, farApart.Read, c)
	}
}

func TestSealedReadOfAnEmptyObject(t *testing.T) {
	body, meta, err := sealedOn(&sealedEndpoint{}).GetSealed(context.Background(), "k")

	require.NoError(t, err)
	assert.Empty(t, body)
	assert.Equal(t, "w", meta["wrapped-data-key"])
}

func TestSealedReadRetriesAFailedPartOnce(t *testing.T) {
	const second = "bytes=8388608-16777215"
	endpoint := &sealedEndpoint{object: patterned(readPartBytes + 1), failing: map[string]int{second: 1}}
	body, _, err := sealedOn(endpoint).GetSealed(context.Background(), "k")

	require.NoError(t, err)
	assert.Len(t, body, readPartBytes+1)
	assert.Equal(t, []string{"bytes=0-8388607", second, second}, spans(endpoint.calls))
	for _, c := range endpoint.calls {
		under(t, farApart.Read, c)
	}

	endpoint = &sealedEndpoint{object: patterned(readPartBytes + 1), failing: map[string]int{second: 2}}
	body, _, err = sealedOn(endpoint).GetSealed(context.Background(), "k")

	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ObjectStoreUnavailable, e.Code)
	assert.Nil(t, body, "a part-read object is never returned")
	assert.Len(t, endpoint.calls, 3, "one retry and no more")
}

func TestSealedPutCeilingGrowsWithTheObject(t *testing.T) {
	for size, want := range map[int]time.Duration{
		10:                  farApart.Put,
		readPartBytes:       farApart.Put,
		readPartBytes + 1:   farApart.Put + farApart.PutPerPart,
		2 * readPartBytes:   farApart.Put + farApart.PutPerPart,
		2*readPartBytes + 1: farApart.Put + 2*farApart.PutPerPart,
	} {
		endpoint := &sealedEndpoint{}
		require.NoError(t, sealedOn(endpoint).PutSealed(context.Background(), "k", make([]byte, size), time.Now().Add(time.Hour), nil))
		require.Len(t, endpoint.calls, 1)
		under(t, want, endpoint.calls[0])
	}
}

func TestSealedHeadAndListingRunUnderTheReadCeiling(t *testing.T) {
	endpoint := &sealedEndpoint{}
	sealed := sealedOn(endpoint)
	_, err := sealed.HeadSealed(context.Background(), "k")
	require.NoError(t, err)
	require.NoError(t, sealed.ListSealed(context.Background(), "tenants/t/", func(port.SealedObject) error { return nil }))

	require.Len(t, endpoint.calls, 2)
	for _, c := range endpoint.calls {
		under(t, farApart.Read, c)
	}
}
