package api

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dataflow-poc/workflow-go/internal/config"
	"github.com/dataflow-poc/workflow-go/internal/model"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

func TestPipelineEventBackoffDoublesToACap(t *testing.T) {
	cases := map[int64]time.Duration{0: time.Second, 1: time.Second, 2: 2 * time.Second, 5: 16 * time.Second, 9: 256 * time.Second, 10: pipelineEventMaxBackoff, 64: pipelineEventMaxBackoff}
	for deliveries, want := range cases {
		if got := pipelineEventBackoff(deliveries); got != want {
			t.Errorf("backoff(%d) = %s, want %s", deliveries, got, want)
		}
	}
	total := time.Duration(0)
	for deliveries := int64(1); deliveries < pipelineEventMaxDeliveries; deliveries++ {
		total += pipelineEventBackoff(deliveries)
	}
	if total < 30*time.Minute || total > 2*time.Hour {
		t.Fatalf("an entry is retried for %s before dead-lettering; want roughly an hour to ride out an outage", total)
	}
}

func TestEventAdmissionErrorIsPermanentForPolicyViolations(t *testing.T) {
	zero := 0
	bad := model.PipelineDefinition{Nodes: []model.Node{{ID: "a", Type: "transform.map", TimeoutSec: &zero}}}
	if err := eventAdmissionError(bad, config.Config{}); err == nil {
		t.Fatal("a node with timeoutSec 0 must be rejected for good")
	}
	good := model.PipelineDefinition{Nodes: []model.Node{{ID: "a", Type: "transform.map"}}}
	if err := eventAdmissionError(good, config.Config{}); err != nil {
		t.Fatalf("valid pipeline rejected: %v", err)
	}
}

// testEventConsumer runs against EVENT_STREAM_TEST_REDIS_URL on a stream
// unique to the test, with no backoff and maxDeliveries attempts.
func testEventConsumer(t *testing.T, maxDeliveries int64, deliver func(map[string]interface{}) bool) *eventStreamConsumer {
	t.Helper()
	url := os.Getenv("EVENT_STREAM_TEST_REDIS_URL")
	if url == "" {
		t.Skip("EVENT_STREAM_TEST_REDIS_URL names a disposable Redis")
	}
	options, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	stream := fmt.Sprintf("test:pipeline-events:%d", time.Now().UnixNano())
	t.Cleanup(func() { client.Del(context.Background(), stream, stream+":dead") })
	consumer := &eventStreamConsumer{
		redis: client, stream: stream, dead: stream + ":dead", group: "test-group", consumer: "test-consumer",
		maxDeliveries: maxDeliveries, backoff: func(int64) time.Duration { return 0 }, block: 50 * time.Millisecond,
		deliver:      func(_ context.Context, values map[string]interface{}) bool { return deliver(values) },
		deadLettered: prometheus.NewCounter(prometheus.CounterOpts{Name: "test_dead_lettered_total"}),
	}
	if err := client.XGroupCreateMkStream(context.Background(), stream, consumer.group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	return consumer
}

func addEvent(t *testing.T, c *eventStreamConsumer, eventID string) {
	t.Helper()
	if err := c.redis.XAdd(context.Background(), &redis.XAddArgs{Stream: c.stream, Values: map[string]interface{}{"eventId": eventID, "tenantId": "t1", "topic": "orders"}}).Err(); err != nil {
		t.Fatal(err)
	}
}

// One event that always fails used to hold the consumer in its pending phase,
// so no later event was ever read.
func TestPoisonEventDoesNotBlockLaterEvents(t *testing.T) {
	attempts := map[string]int{}
	consumer := testEventConsumer(t, 3, func(values map[string]interface{}) bool {
		id := stringValue(values["eventId"])
		attempts[id]++
		return !strings.HasPrefix(id, "poison")
	})
	ctx := context.Background()
	addEvent(t, consumer, "poison-1")
	if err := consumer.step(ctx); err != nil {
		t.Fatal(err)
	}
	addEvent(t, consumer, "good-1")
	if err := consumer.step(ctx); err != nil {
		t.Fatal(err)
	}
	if attempts["good-1"] != 1 {
		t.Fatalf("the good event was delivered %d times while the poison event was pending, want 1", attempts["good-1"])
	}
	for i := 0; i < 5; i++ {
		if err := consumer.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if attempts["poison-1"] != 3 {
		t.Fatalf("poison event attempted %d times, want maxDeliveries=3", attempts["poison-1"])
	}
	if attempts["good-1"] != 1 {
		t.Fatalf("good event delivered %d times, want 1", attempts["good-1"])
	}
	dead, err := consumer.redis.XRange(ctx, consumer.dead, "-", "+").Result()
	if err != nil || len(dead) != 1 {
		t.Fatalf("dead-letter stream = %v, %v; want the poison event", dead, err)
	}
	if got := stringValue(dead[0].Values["eventId"]); got != "poison-1" {
		t.Fatalf("dead-lettered eventId = %q", got)
	}
	if stringValue(dead[0].Values["deliveries"]) != "3" || stringValue(dead[0].Values["originalId"]) == "" {
		t.Fatalf("dead-letter entry lacks delivery details: %v", dead[0].Values)
	}
	if length := consumer.redis.XLen(ctx, consumer.stream).Val(); length != 0 {
		t.Fatalf("main stream still holds %d entries", length)
	}
	pending, err := consumer.redis.XPending(ctx, consumer.stream, consumer.group).Result()
	if err != nil || pending.Count != 0 {
		t.Fatalf("pending = %+v, %v; want none", pending, err)
	}
	var metric dto.Metric
	if err := consumer.deadLettered.Write(&metric); err != nil {
		t.Fatal(err)
	}
	if got := metric.GetCounter().GetValue(); got != 1 {
		t.Fatalf("dead-letter counter = %v, want 1", got)
	}
}

// A transient failure is retried and, once it succeeds, acked and removed.
func TestTransientEventFailureIsRetried(t *testing.T) {
	failures := 2
	delivered := 0
	consumer := testEventConsumer(t, 10, func(map[string]interface{}) bool {
		if failures > 0 {
			failures--
			return false
		}
		delivered++
		return true
	})
	ctx := context.Background()
	addEvent(t, consumer, "flaky-1")
	for i := 0; i < 4; i++ {
		if err := consumer.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if delivered != 1 {
		t.Fatalf("delivered %d times, want 1", delivered)
	}
	if length := consumer.redis.XLen(ctx, consumer.dead).Val(); length != 0 {
		t.Fatalf("a recovered event was dead-lettered (%d)", length)
	}
	if length := consumer.redis.XLen(ctx, consumer.stream).Val(); length != 0 {
		t.Fatalf("main stream still holds %d entries", length)
	}
}

// An entry waiting for its backoff is not redelivered early.
func TestPendingEventWaitsForItsBackoff(t *testing.T) {
	attempts := 0
	consumer := testEventConsumer(t, 10, func(map[string]interface{}) bool {
		attempts++
		return false
	})
	consumer.backoff = func(int64) time.Duration { return time.Hour }
	ctx := context.Background()
	addEvent(t, consumer, "slow-1")
	for i := 0; i < 3; i++ {
		if err := consumer.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if attempts != 1 {
		t.Fatalf("attempted %d times inside the backoff window, want 1", attempts)
	}
	waiting, err := consumer.retryPending(ctx)
	if err != nil || waiting != 1 {
		t.Fatalf("retryPending = %d, %v; want 1 waiting", waiting, err)
	}
}
