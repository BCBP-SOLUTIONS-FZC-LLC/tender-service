package main

import (
	"context"
	"fmt"
	"path"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/glue"
	"github.com/google/uuid"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/entitlements"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/eventbus"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/token"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// relayBatch is the number of outbox rows a poll publishes (§8.4).
const relayBatch = 50

// registryLookupTimeout bounds one schema version lookup at the start (§6.1).
const registryLookupTimeout = 10 * time.Second

// publishCodec resolves, once, the registry version of every produced event type, so the relay frames each payload with
// the version of the schema this binary validates against. A type that is not registered, or a registry that does not
// answer, stops the worker with the type named: publishing under the wrong contract is worse than not starting
// (§6.1, §17.1.3 rule 6, §17.1.4). The registry must hold the release's schemas before the worker starts (make schema-verify).
func publishCodec(ctx context.Context, cfg *config.Config) (events.Codec, error) {
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Storage.AWSRegion))
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	produced, err := apispec.Produced()
	if err != nil {
		return nil, err
	}
	registry := eventbus.NewRegistry(glue.NewFromConfig(awsCfg), registryLookupTimeout)
	codec, err := eventbus.NewCodec(ctx, registry, cfg.Events.SchemaRegistryName, produced)
	if err != nil {
		return nil, fmt.Errorf("publish codec: %w", err)
	}
	return codec, nil
}

// relay publishes the outbox to the Tender topic, in commit order per ordering key (§8.4).
func relay(ctx context.Context, cfg *config.Config, pool *pgcommon.Pool, log port.Logger) (*outbox.Runner, error) {
	codec, err := publishCodec(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pub, err := events.NewSNSPublisher(events.SNSConfig{TopicARN: cfg.Events.TopicARN, Region: cfg.Storage.AWSRegion, Logger: log},
		events.WithCodec(codec))
	if err != nil {
		return nil, fmt.Errorf("outbox publisher: %w", err)
	}
	return outbox.NewRunner(outbox.Config{
		Pool: pool, Publisher: pub, Logger: log, PollInterval: cfg.Events.OutboxPollInterval,
		BatchSize: relayBatch, MaxAttempts: int(cfg.Events.OutboxMaxAttempts),
	})
}

// consumers builds one SQS consumer per configured queue, each with its dispatcher (§6.3.2, §6.3.4). Under RESTORE_HOLD
// it builds none (§20.3 rule 3).
func consumers(cfg *config.Config, inbox *postgres.Inbox, cache port.Cache, handlers map[string]map[string][]consumer.Handler,
	m port.Metrics, log port.Logger,
) ([]func(context.Context) error, error) {
	if cfg.Process.RestoreHold {
		log.Info("inbound consumers stopped under the restore hold", nil)
		return nil, nil
	}
	var runs []func(context.Context) error
	for name, url := range cfg.Events.Queues {
		key := consumer.QueueKeys[name]
		// An unhandled message is acknowledged, so the scan queue waits for its handler (LLD §6.2.2.16).
		if key == "documentscan" && len(handlers[key]) == 0 {
			log.Info("inbound queue has no handler and is not consumed", map[string]any{"consumer": key})
			continue
		}
		dlq, err := events.NewSQSDLQPublisher(events.DLQConfig{Region: cfg.Storage.AWSRegion, ConsumerName: "tender-service/" + key, Logger: log})
		if err != nil {
			return nil, fmt.Errorf("%s dead-letter publisher: %w", key, err)
		}
		d := consumer.NewDispatcher(consumer.Queue{Name: path.Base(url), URL: url, Consumer: key, Handlers: handlers[key]},
			inbox, cache, dlq, m, log)
		c, err := events.NewSQSConsumer(events.SQSConfig{QueueURL: url, Region: cfg.Storage.AWSRegion, Logger: log}, d.Handle,
			consumerOptions(cfg, dlq)...)
		if err != nil {
			return nil, fmt.Errorf("%s consumer: %w", key, err)
		}
		runs = append(runs, c.Start)
	}
	return runs, nil
}

// consumerOptions samples each queue's depth and its dead-letter queue's depth once per scrape interval, which are the
// series of TenderInboundBacklog and TenderDeadLetters (§13.3). Producers that publish through a schema registry frame
// their payloads, so every consumer strips the frame; a plain JSON payload passes through untouched (§17 rule 6).
func consumerOptions(cfg *config.Config, dlq events.DLQPublisher) []events.ConsumerOption {
	return []events.ConsumerOption{
		events.WithVisibilityTimeout(cfg.Events.VisibilityTimeout), events.WithMaxReceiveCount(int(cfg.Events.MaxReceiveCount)),
		events.WithDLQForwarding(dlq), events.WithQueueDepthMetrics(gaugeInterval),
		events.WithConsumerCodec(events.GlueDecodeCodec{}),
	}
}

// consumerKeys lists the consumer keys of the configured queues, for the inbox stores.
func consumerKeys(cfg *config.Config) []string {
	keys := make([]string, 0, len(cfg.Events.Queues))
	for name := range cfg.Events.Queues {
		keys = append(keys, consumer.QueueKeys[name])
	}
	return keys
}

// eventDelivery builds the outbox relay on the relay pool and the consumers on the inbox pool (§6.3, §8.4).
func eventDelivery(ctx context.Context, cfg *config.Config, inboxPool, relayPool *pgcommon.Pool, cache port.Cache, modules moduleHandlers,
	m port.Metrics, log port.Logger,
) ([]func(context.Context) error, error) {
	runner, err := relay(ctx, cfg, relayPool, log)
	if err != nil {
		return nil, err
	}
	inbox, err := postgres.NewInbox(inboxPool, consumerKeys(cfg)...)
	if err != nil {
		return nil, err
	}
	runs, err := consumers(cfg, inbox, cache, handlers(modules), m, log)
	if err != nil {
		return nil, err
	}
	return append(runs, runner.Start), nil
}

// handlers lists each consumer key's handlers by event type, in module order (§6.3.1, §6.3.2 step 6).
// moduleHandlers are the handlers each module registers, keyed by consumer key.
type moduleHandlers map[string]map[string][]consumer.Handler

func handlers(modules moduleHandlers) map[string]map[string][]consumer.Handler {
	entitlementKey := func(ev consumer.Event) []string {
		if ev.TenantID == uuid.Nil {
			return nil
		}
		return []string{entitlements.Key(ev.TenantID)}
	}
	profileKey := func(ev consumer.Event) []string {
		if ev.TenantID == uuid.Nil {
			return nil
		}
		return []string{domainprofile.LatestKey(ev.TenantID)}
	}
	principalKey := func(ev consumer.Event) []string {
		if ev.TenantID == uuid.Nil {
			return nil
		}
		return []string{token.Key(ev.TenantID)}
	}
	out := map[string]map[string][]consumer.Handler{
		"entitlements":       {"TenantEntitlementsChanged": {consumer.Invalidate(entitlementKey)}},
		"domainprofile":      {"DomainProfilePublished": {consumer.Invalidate(profileKey)}},
		"iam_serviceaccount": {"ServiceAccountRegistered": {consumer.Invalidate(principalKey)}},
		"membership":         {"TenantStateChanged": {consumer.Invalidate(entitlementKey)}},
	}
	for key, byType := range modules {
		if out[key] == nil {
			out[key] = map[string][]consumer.Handler{}
		}
		for eventType, hs := range byType {
			out[key][eventType] = append(out[key][eventType], hs...)
		}
	}
	return out
}
