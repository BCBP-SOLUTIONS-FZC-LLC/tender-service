package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/token"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// sqsStub answers the SQS JSON protocol for a consumer that samples depth: an empty receive that waits for the client to
// give up, and the attributes of one queue and its dead-letter queue.
func sqsStub(t *testing.T, attributes map[string]map[string]string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonSQS.GetQueueAttributes":
			var in struct{ QueueUrl string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			_ = json.NewEncoder(w).Encode(map[string]any{"Attributes": attributes[in.QueueUrl]})
		case "AmazonSQS.ReceiveMessage":
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func gaugeValue(t *testing.T, reg *prometheus.Registry, name, queue string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "queue" && l.GetValue() == queue {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

// sqsDeliverOnce answers the first receive with one message of the given body and holds every later receive until the
// client gives up.
func sqsDeliverOnce(t *testing.T, body string) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if r.Header.Get("X-Amz-Target") != "AmazonSQS.ReceiveMessage" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		first := false
		once.Do(func() { first = true })
		if first {
			_ = json.NewEncoder(w).Encode(map[string]any{"Messages": []map[string]any{{
				"MessageId": "m1", "ReceiptHandle": "r1", "Body": body,
				"Attributes": map[string]string{"ApproximateReceiveCount": "1"},
			}}})
			return
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func TestConsumerOptionsDecodeAGlueFramedPayload(t *testing.T) {
	payload := []byte(`{"instance_id":"i-1"}`)
	framed := append([]byte{0x03, 0x00}, make([]byte, 16)...)
	framed = append(framed, payload...)
	body, err := json.Marshal(map[string]any{
		"id": "0190f1f0-0000-7000-8000-000000000001", "type": "InstanceCompleted", "source": "execution-service",
		"time": "2026-01-01T00:00:00Z", "dataschema": "0190f1f0-0000-7000-8000-0000000000aa",
		"data": base64.StdEncoding.EncodeToString(framed),
	})
	require.NoError(t, err)
	srv := sqsDeliverOnce(t, string(body))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL_SQS", srv.URL)

	got := make(chan json.RawMessage, 1)
	cfg := &config.Config{Events: config.Events{VisibilityTimeout: time.Minute, MaxReceiveCount: 3}}
	c, err := events.NewSQSConsumer(events.SQSConfig{QueueURL: srv.URL + "/123456789012/wf-q", Region: "ap-south-1", Logger: nopLog{}},
		func(_ context.Context, env events.Envelope[json.RawMessage]) error {
			got <- env.Payload
			return nil
		}, consumerOptions(cfg, nil)...)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = c.Start(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	select {
	case p := <-got:
		assert.JSONEq(t, string(payload), string(p), "the handler sees the JSON payload without the Glue header")
	case <-time.After(10 * time.Second):
		t.Fatal("the framed message never reached the handler")
	}
}

func TestConsumersSampleQueueAndDeadLetterDepth(t *testing.T) {
	const (
		queue = "https://sqs.ap-south-1.amazonaws.com/123456789012/wf-q"
		dlq   = "https://sqs.ap-south-1.amazonaws.com/123456789012/wf-dlq"
	)
	srv := sqsStub(t, map[string]map[string]string{
		queue: {
			"ApproximateNumberOfMessages": "3",
			"RedrivePolicy":               `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123456789012:wf-dlq","maxReceiveCount":5}`,
		},
		dlq: {"ApproximateNumberOfMessages": "2"},
	})
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL_SQS", srv.URL)
	reg := prometheus.NewRegistry()
	_, err := events.InitMetrics(events.MetricsIdentity{Domain: "tender_management", Service: "tender-service", Environment: "test"}, reg)
	require.NoError(t, err)

	cfg := &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events: config.Events{
			Queues: map[string]string{"QUEUE_URL_WF_WORKFLOW": queue}, VisibilityTimeout: time.Minute, MaxReceiveCount: 3,
		},
	}
	runs, err := consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, nopLog{})
	require.NoError(t, err)
	require.Len(t, runs, 1)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, run := range runs {
		wg.Go(func() { _ = run(ctx) })
	}
	defer func() {
		cancel()
		wg.Wait()
	}()

	require.Eventually(t, func() bool {
		_, hasDLQ := gaugeValue(t, reg, "platform_dlq_depth", "wf-q")
		return hasDLQ
	}, 10*time.Second, 20*time.Millisecond, "the consumer samples the depth of the queue and of its dead-letter queue")
	depth, _ := gaugeValue(t, reg, "platform_queue_depth", "wf-q")
	dead, _ := gaugeValue(t, reg, "platform_dlq_depth", "wf-q")
	assert.InDelta(t, 3, depth, 0)
	assert.InDelta(t, 2, dead, 0)
}

func TestServiceAccountRegisteredDeletesTheCachedPrincipal(t *testing.T) {
	hs := handlers(moduleHandlers{})["iam_serviceaccount"]["ServiceAccountRegistered"]
	require.Len(t, hs, 1)
	tenant := uuid.New()

	keys, err := hs[0].Apply(context.Background(), consumer.Event{Type: "ServiceAccountRegistered", TenantID: tenant}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{token.Key(tenant)}, keys)

	keys, err = hs[0].Apply(context.Background(), consumer.Event{Type: "ServiceAccountRegistered"}, nil)
	require.NoError(t, err)
	assert.Empty(t, keys, "an event about no tenant deletes nothing")
}
