package main

import (
	"context"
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
