package main

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/uuid"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/entitlements"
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

// sqsPoison is a queue whose one message has been received too often, with its dead-letter queue. It records the
// visibility timeout of the first receive, the forward to the dead-letter queue and the delete of the original.
type sqsPoison struct {
	srv       *httptest.Server
	visible   chan int32
	forwarded chan dlqForward
	deleted   chan string
}

type dlqForward struct {
	QueueURL   string
	Body       string
	Attributes map[string]string
}

func newSQSPoison(t *testing.T, dlqName string) *sqsPoison {
	t.Helper()
	p := &sqsPoison{visible: make(chan int32, 1), forwarded: make(chan dlqForward, 1), deleted: make(chan string, 1)}
	release := make(chan struct{})
	var once sync.Once
	body := `{"id":"0190f1f0-0000-7000-8000-000000000001","type":"InstanceCompleted","source":"execution-service","time":"2026-01-01T00:00:00Z","data":{"instance_id":"i-1"}}`
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonSQS.ReceiveMessage":
			var in struct{ VisibilityTimeout int32 }
			_ = json.NewDecoder(r.Body).Decode(&in)
			first := false
			once.Do(func() { first = true })
			if !first {
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			p.visible <- in.VisibilityTimeout
			_ = json.NewEncoder(w).Encode(map[string]any{"Messages": []map[string]any{{
				"MessageId": "m1", "ReceiptHandle": "r1", "Body": body, "Attributes": map[string]string{"ApproximateReceiveCount": "4"},
			}}})
		case "AmazonSQS.GetQueueAttributes":
			_ = json.NewEncoder(w).Encode(map[string]any{"Attributes": map[string]string{
				"RedrivePolicy": `{"deadLetterTargetArn":"arn:aws:sqs:ap-south-1:123456789012:` + dlqName + `","maxReceiveCount":5}`,
			}})
		case "AmazonSQS.GetQueueUrl":
			_ = json.NewEncoder(w).Encode(map[string]string{"QueueUrl": p.srv.URL + "/123456789012/" + dlqName})
		case "AmazonSQS.SendMessage":
			var in struct {
				QueueUrl          string
				MessageBody       string
				MessageAttributes map[string]struct{ StringValue string }
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			attrs := map[string]string{}
			for k, v := range in.MessageAttributes {
				attrs[k] = v.StringValue
			}
			p.forwarded <- dlqForward{QueueURL: in.QueueUrl, Body: in.MessageBody, Attributes: attrs}
			sum := md5.Sum([]byte(in.MessageBody))
			_ = json.NewEncoder(w).Encode(map[string]string{"MessageId": "d1", "MD5OfMessageBody": hex.EncodeToString(sum[:])})
		case "AmazonSQS.DeleteMessage":
			var in struct{ QueueUrl, ReceiptHandle string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			p.deleted <- in.QueueUrl + " " + in.ReceiptHandle
			_, _ = w.Write([]byte("{}"))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(p.srv.Close)
	t.Cleanup(func() { close(release) })
	return p
}

func TestConsumersApplyTheConfiguredLimitsAndForwardAMessageReceivedTooOften(t *testing.T) {
	const dlqName = "wf-dlq"
	p := newSQSPoison(t, dlqName)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL_SQS", p.srv.URL)
	queue := p.srv.URL + "/123456789012/wf-q"
	cfg := &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events: config.Events{
			Queues: map[string]string{"QUEUE_URL_WF_WORKFLOW": queue}, VisibilityTimeout: 90 * time.Second, MaxReceiveCount: 3,
		},
	}
	// A nil inbox and cache: a message past the receive limit never reaches the handlers.
	runs, err := consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, nopLog{})
	require.NoError(t, err)
	require.Len(t, runs, 1)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = runs[0](ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()
	bound := time.After(30 * time.Second)

	select {
	case seconds := <-p.visible:
		assert.Equal(t, int32(90), seconds, "the receive hides a message for the configured visibility timeout")
	case <-bound:
		t.Fatal("the consumer never received")
	}
	select {
	case got := <-p.forwarded:
		assert.Equal(t, p.srv.URL+"/123456789012/"+dlqName, got.QueueURL, "the message goes to the dead-letter queue of its queue")
		assert.JSONEq(t, `{"id":"0190f1f0-0000-7000-8000-000000000001","type":"InstanceCompleted","source":"execution-service","time":"2026-01-01T00:00:00Z","data":{"instance_id":"i-1"}}`, got.Body)
		assert.Equal(t, "receive count 4 exceeded consumer max receive count 3", got.Attributes["DLQReason"], "the configured receive limit applies")
		assert.Equal(t, "tender-service/wf_workflow", got.Attributes["ConsumerName"], "the consumer is named by its key")
	case <-bound:
		t.Fatal("the message was never forwarded to the dead-letter queue")
	}
	select {
	case got := <-p.deleted:
		assert.Equal(t, queue+" r1", got, "the forwarded message leaves its queue")
	case <-bound:
		t.Fatal("the forwarded message was never deleted from its queue")
	}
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

// glueStub answers the Glue JSON protocol's GetSchemaByDefinition for the registry. A schema in missing is answered with
// EntityNotFoundException, and one in pending with a PENDING version; every other schema gets its own AVAILABLE version.
type glueStub struct {
	missing, pending map[string]bool
	mu               sync.Mutex
	asked            []string
	ids              map[string]string
}

func newGlueStub(t *testing.T, missing, pending map[string]bool) *glueStub {
	t.Helper()
	s := &glueStub{missing: missing, pending: pending, ids: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL_GLUE", srv.URL)
	return s
}

func (s *glueStub) serve(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SchemaId struct{ RegistryName, SchemaName string }
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	name := in.SchemaId.SchemaName
	s.asked = append(s.asked, in.SchemaId.RegistryName+"/"+name)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if s.missing[name] {
		w.Header().Set("X-Amzn-Errortype", "EntityNotFoundException")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"__type":"EntityNotFoundException","Message":"Schema version is not found"}`))
		return
	}
	if s.ids[name] == "" {
		s.ids[name] = uuid.NewString()
	}
	status := "AVAILABLE"
	if s.pending[name] {
		status = "PENDING"
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"SchemaVersionId": s.ids[name], "Status": status, "DataFormat": "JSON"})
}

func publishConfig(registry string) *config.Config {
	return &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events:  config.Events{SchemaRegistryName: registry},
	}
}

func TestPublishCodecFramesEveryProducedEventWithItsRegistryVersion(t *testing.T) {
	stub := newGlueStub(t, nil, nil)
	produced, err := apispec.Produced()
	require.NoError(t, err)

	codec, err := publishCodec(t.Context(), publishConfig("tender-events"))

	require.NoError(t, err)
	assert.Len(t, stub.asked, len(produced), "one lookup per produced event type")
	for _, asked := range stub.asked {
		assert.True(t, strings.HasPrefix(asked, "tender-events/"), asked)
	}
	framed, schemaID, err := codec.Encode(t.Context(), "TenderActivated", json.RawMessage(`{"a":1}`))
	require.NoError(t, err)
	assert.Equal(t, stub.ids["TenderActivated"], schemaID, "dataschema names the version of the schema")
	assert.Equal(t, byte(0x03), framed[0])
	assert.JSONEq(t, `{"a":1}`, string(framed[18:]))
}

func TestPublishCodecStopsTheWorkerNamingTheTypeNotRegistered(t *testing.T) {
	newGlueStub(t, map[string]bool{"TenderActivated": true}, nil)

	_, err := publishCodec(t.Context(), publishConfig("tender-events"))

	assert.ErrorContains(t, err, `"TenderActivated"`)
}

func TestPublishCodecStopsTheWorkerForAVersionNotYetAvailable(t *testing.T) {
	newGlueStub(t, nil, map[string]bool{"TenderHeld": true})

	_, err := publishCodec(t.Context(), publishConfig("tender-events"))

	assert.ErrorContains(t, err, `"TenderHeld"`)
	assert.ErrorContains(t, err, "PENDING")
}

func TestPublishCodecStopsTheWorkerWhenTheRegistryIsUnreachable(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL_GLUE", "http://127.0.0.1:1")

	_, err := publishCodec(t.Context(), publishConfig("tender-events"))

	assert.ErrorContains(t, err, "tender-events")
}

func TestPublishCodecStopsTheWorkerWhenTheAWSSettingsAreRefused(t *testing.T) {
	stub := newGlueStub(t, nil, nil)
	t.Setenv("AWS_MAX_ATTEMPTS", "many")

	_, err := publishCodec(t.Context(), publishConfig("tender-events"))

	assert.ErrorContains(t, err, "aws config")
	assert.Empty(t, stub.asked, "no registry lookup is made without settings")
}

func TestPublishCodecRefusesAnEmptyRegistryName(t *testing.T) {
	stub := newGlueStub(t, nil, nil)

	_, err := publishCodec(t.Context(), publishConfig(""))

	assert.ErrorContains(t, err, "Registry is required")
	assert.Empty(t, stub.asked, "an empty name never falls back to plain JSON (§17.1.3 rule 6)")
}

func TestRelayStopsBeforeBuildingThePublisherWhenAnEventTypeIsNotRegistered(t *testing.T) {
	newGlueStub(t, map[string]bool{"TenderActivated": true}, nil)
	cfg := publishConfig("tender-events")
	cfg.Events.TopicARN = "arn:aws:sns:ap-south-1:123456789012:tender-events"

	_, err := relay(t.Context(), cfg, nil, nopLog{})

	assert.ErrorContains(t, err, `"TenderActivated"`)
}

func TestRelayNamesThePublisherThatCannotBeBuilt(t *testing.T) {
	newGlueStub(t, nil, nil)

	_, err := relay(t.Context(), publishConfig("tender-events"), nil, nopLog{})

	assert.ErrorContains(t, err, "outbox publisher", "a relay with no topic does not start")
}

func TestConsumersNameTheQueueThatCannotBeBuilt(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	cfg := &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events: config.Events{
			Queues: map[string]string{"QUEUE_URL_WF_WORKFLOW": ""}, VisibilityTimeout: time.Minute, MaxReceiveCount: 3,
		},
	}
	build := func() ([]func(context.Context) error, error) {
		return consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, nopLog{})
	}

	runs, err := build()
	require.ErrorContains(t, err, "wf_workflow consumer")
	assert.Empty(t, runs)

	// The SDK refuses its settings, so the dead-letter publisher, built first, fails.
	t.Setenv("AWS_MAX_ATTEMPTS", "many")
	runs, err = build()
	require.ErrorContains(t, err, "wf_workflow dead-letter publisher")
	assert.Empty(t, runs)
}

// A message of a queue with no handler would be acknowledged and lost. The empty URL fails the build of any consumer
// that is made for it.
func TestTheScanQueueIsNotConsumedWithoutAHandler(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	cfg := &config.Config{
		Storage: config.Storage{AWSRegion: "ap-south-1"},
		Events: config.Events{
			Queues: map[string]string{"QUEUE_URL_DOCUMENTSCAN": ""}, VisibilityTimeout: time.Minute, MaxReceiveCount: 3,
		},
	}

	runs, err := consumers(cfg, nil, nil, handlers(moduleHandlers{}), port.NopMetrics{}, nopLog{})
	require.NoError(t, err)
	assert.Empty(t, runs)

	handled := moduleHandlers{"documentscan": {"DocumentScanCompleted": {{}}}}
	_, err = consumers(cfg, nil, nil, handlers(handled), port.NopMetrics{}, nopLog{})
	require.ErrorContains(t, err, "documentscan consumer")
}

func TestEventDeliveryRunsNothingWhenOnePartCannotBeBuilt(t *testing.T) {
	newGlueStub(t, nil, nil)
	cfg := publishConfig("tender-events")
	cfg.Events.Queues = map[string]string{"QUEUE_URL_WF_WORKFLOW": ""}
	cfg.Events.VisibilityTimeout, cfg.Events.MaxReceiveCount, cfg.Events.OutboxPollInterval, cfg.Events.OutboxMaxAttempts = time.Minute, 3, time.Second, 5
	deliver := func(inbox, relay *pgcommon.Pool) ([]func(context.Context) error, error) {
		return eventDelivery(t.Context(), cfg, inbox, relay, nil, moduleHandlers{}, port.NopMetrics{}, nopLog{})
	}

	runs, err := deliver(&pgcommon.Pool{}, &pgcommon.Pool{})
	require.ErrorContains(t, err, "outbox publisher")
	assert.Empty(t, runs, "the relay")

	cfg.Events.TopicARN = "arn:aws:sns:ap-south-1:123456789012:tender-events"
	runs, err = deliver(nil, &pgcommon.Pool{})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "outbox publisher")
	assert.Empty(t, runs, "the inbox")

	runs, err = deliver(&pgcommon.Pool{}, &pgcommon.Pool{})
	require.ErrorContains(t, err, "wf_workflow consumer")
	assert.Empty(t, runs, "a consumer")
}

func TestModuleHandlersFollowTheBuiltInOfTheSameEvent(t *testing.T) {
	tenant := uuid.New()
	named := func(key string) consumer.Handler {
		return consumer.Handler{Apply: func(context.Context, consumer.Event, any) ([]string, error) { return []string{key}, nil }}
	}
	got := handlers(moduleHandlers{
		"membership":  {"TenantStateChanged": {named("first"), named("second")}, "MembershipRevoked": {named("revoked")}},
		"wf_workflow": {"WorkflowInstanceCompleted": {named("ended")}},
	})
	keys := func(queue, event string) []string {
		var out []string
		for _, h := range got[queue][event] {
			k, err := h.Apply(t.Context(), consumer.Event{Type: event, TenantID: tenant}, nil)
			require.NoError(t, err)
			out = append(out, k...)
		}
		return out
	}

	assert.Equal(t, []string{entitlements.Key(tenant), "first", "second"}, keys("membership", "TenantStateChanged"))
	assert.Equal(t, []string{"revoked"}, keys("membership", "MembershipRevoked"))
	assert.Equal(t, []string{"ended"}, keys("wf_workflow", "WorkflowInstanceCompleted"), "a queue with no built-in gets its own map")
	assert.Equal(t, []string{entitlements.Key(tenant)}, keys("entitlements", "TenantEntitlementsChanged"), "the other built-ins stay")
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

func TestBuiltInCacheEventsDeleteTheKeyOfTheirTenant(t *testing.T) {
	tenant := uuid.New()
	cases := []struct{ queue, event, key string }{
		{"entitlements", "TenantEntitlementsChanged", entitlements.Key(tenant)},
		{"membership", "TenantStateChanged", entitlements.Key(tenant)},
		{"domainprofile", "DomainProfilePublished", domainprofile.LatestKey(tenant)},
	}
	for _, tc := range cases {
		hs := handlers(moduleHandlers{})[tc.queue][tc.event]
		require.Len(t, hs, 1, tc.event)
		keys, err := hs[0].Apply(context.Background(), consumer.Event{Type: tc.event, TenantID: tenant}, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{tc.key}, keys, tc.event)
		keys, err = hs[0].Apply(context.Background(), consumer.Event{Type: tc.event}, nil)
		require.NoError(t, err)
		assert.Empty(t, keys, "%s about no tenant deletes nothing", tc.event)
	}
}
