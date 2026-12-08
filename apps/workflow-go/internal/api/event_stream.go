package api

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

const (
	pipelineEventStream     = "dataflow:pipeline-events"
	pipelineEventDeadStream = "dataflow:pipeline-events:dead"
	pipelineEventGroup      = "dataflow-api"
	pipelineEventConsumer   = "control-plane"
	// pipelineEventMaxDeliveries caps attempts per entry. With the backoff
	// below an entry is retried for about an hour before it is dead-lettered,
	// which rides out a Temporal or database restart.
	pipelineEventMaxDeliveries = 20
	pipelineEventMaxBackoff    = 5 * time.Minute
	// pipelineEventDeadMaxLen bounds the dead-letter stream (approximately).
	pipelineEventDeadMaxLen = 10000
)

// eventStreamConsumer delivers dataflow:pipeline-events entries. A failed
// entry stays pending and is retried with backoff while new entries keep
// flowing; past maxDeliveries it moves to the dead-letter stream, so one
// entry can never stall event and asset triggers for every tenant.
type eventStreamConsumer struct {
	redis         *redis.Client
	stream        string
	dead          string
	group         string
	consumer      string
	maxDeliveries int64
	backoff       func(deliveries int64) time.Duration
	block         time.Duration
	// deliver reports whether the entry is done (delivered, or rejected for
	// good); false means retry later.
	deliver      func(ctx context.Context, values map[string]interface{}) bool
	deadLettered prometheus.Counter
}

func newPipelineEventConsumer(s *Server) *eventStreamConsumer {
	return &eventStreamConsumer{
		redis: s.Redis, stream: pipelineEventStream, dead: pipelineEventDeadStream,
		group: pipelineEventGroup, consumer: pipelineEventConsumer,
		maxDeliveries: pipelineEventMaxDeliveries, backoff: pipelineEventBackoff, block: 5 * time.Second,
		deliver: func(ctx context.Context, values map[string]interface{}) bool {
			field := func(name string) string { return stringValue(values[name]) }
			return s.deliverEvent(ctx, field("tenantId"), model.Environment(field("environment")), field("topic"), field("payload"), field("eventId"), true)
		},
		deadLettered: s.EventsDeadLettered,
	}
}

// pipelineEventBackoff waits 1s after the first failed delivery, doubling up
// to pipelineEventMaxBackoff.
func pipelineEventBackoff(deliveries int64) time.Duration {
	if deliveries < 1 {
		deliveries = 1
	}
	if deliveries > 20 {
		return pipelineEventMaxBackoff
	}
	delay := time.Second << (deliveries - 1)
	if delay > pipelineEventMaxBackoff {
		return pipelineEventMaxBackoff
	}
	return delay
}

func (c *eventStreamConsumer) run(ctx context.Context) {
	if err := c.redis.XGroupCreateMkStream(ctx, c.stream, c.group, "0").Err(); err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		slog.Error("event stream group failed", "error", err)
		return
	}
	for ctx.Err() == nil {
		if err := c.step(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("event stream read failed", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

// step retries the pending entries that are due, then reads new entries. While
// entries wait for their backoff the read blocks for at most a second, so a
// retry is not held up behind an idle stream.
func (c *eventStreamConsumer) step(ctx context.Context) error {
	waiting, err := c.retryPending(ctx)
	if err != nil {
		return err
	}
	block := c.block
	if waiting > 0 && block > time.Second {
		block = time.Second
	}
	result, err := c.redis.XReadGroup(ctx, &redis.XReadGroupArgs{Group: c.group, Consumer: c.consumer, Streams: []string{c.stream, ">"}, Count: 20, Block: block}).Result()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return err
	}
	for _, batch := range result {
		for _, message := range batch.Messages {
			c.handle(ctx, message)
		}
	}
	return nil
}

func (c *eventStreamConsumer) handle(ctx context.Context, message redis.XMessage) {
	if !c.deliver(ctx, message.Values) {
		return // stays pending; retryPending picks it up after its backoff
	}
	if err := c.redis.XAck(ctx, c.stream, c.group, message.ID).Err(); err == nil {
		_ = c.redis.XDel(ctx, c.stream, message.ID).Err()
	}
}

// retryPending redelivers due entries, dead-letters those out of attempts and
// returns how many are still waiting for their backoff.
func (c *eventStreamConsumer) retryPending(ctx context.Context) (int, error) {
	pending, err := c.redis.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: c.stream, Group: c.group, Start: "-", End: "+", Count: 100}).Result()
	if err != nil {
		return 0, err
	}
	waiting := 0
	for _, entry := range pending {
		if entry.RetryCount >= c.maxDeliveries {
			c.deadLetter(ctx, entry)
			continue
		}
		delay := c.backoff(entry.RetryCount)
		if entry.Idle < delay {
			waiting++
			continue
		}
		// XCLAIM counts a delivery and resets the idle time.
		messages, err := c.redis.XClaim(ctx, &redis.XClaimArgs{Stream: c.stream, Group: c.group, Consumer: c.consumer, MinIdle: delay, Messages: []string{entry.ID}}).Result()
		if err != nil {
			return waiting, err
		}
		if len(messages) == 0 {
			// Deleted from the stream but still pending: nothing to deliver.
			_ = c.redis.XAck(ctx, c.stream, c.group, entry.ID).Err()
			continue
		}
		for _, message := range messages {
			c.handle(ctx, message)
		}
	}
	return waiting, nil
}

// deadLetter moves an entry that failed maxDeliveries times to the dead
// stream, where an operator can inspect it (XRANGE) and replay it with XADD.
func (c *eventStreamConsumer) deadLetter(ctx context.Context, entry redis.XPendingExt) {
	messages, err := c.redis.XRange(ctx, c.stream, entry.ID, entry.ID).Result()
	if err != nil {
		slog.Warn("event stream dead-letter read failed", "id", entry.ID, "error", err)
		return
	}
	values := map[string]interface{}{"originalId": entry.ID, "deliveries": entry.RetryCount, "deadLetteredAt": time.Now().UTC().Format(time.RFC3339)}
	if len(messages) > 0 {
		for key, value := range messages[0].Values {
			values[key] = value
		}
		if err := c.redis.XAdd(ctx, &redis.XAddArgs{Stream: c.dead, MaxLen: pipelineEventDeadMaxLen, Approx: true, Values: values}).Err(); err != nil {
			slog.Warn("event stream dead-letter write failed", "id", entry.ID, "error", err)
			return
		}
	}
	if err := c.redis.XAck(ctx, c.stream, c.group, entry.ID).Err(); err != nil {
		slog.Warn("event stream dead-letter ack failed", "id", entry.ID, "error", err)
		return
	}
	_ = c.redis.XDel(ctx, c.stream, entry.ID).Err()
	if c.deadLettered != nil {
		c.deadLettered.Inc()
	}
	slog.Error("pipeline event moved to the dead-letter stream after repeated delivery failures",
		"id", entry.ID, "deliveries", entry.RetryCount, "stream", c.dead,
		"tenant", stringValue(values["tenantId"]), "topic", stringValue(values["topic"]), "eventId", stringValue(values["eventId"]))
}
