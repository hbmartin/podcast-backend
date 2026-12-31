package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/hbmartin/podcast-backend/telemetry"
)

func TestTasksJoinTheTraceThatQueuedThem(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	redisServer := miniredis.RunT(t)
	queueClient, err := NewQueueClient("redis://" + redisServer.Addr())
	require.NoError(t, err)
	defer queueClient.Close()

	ctx, request := telemetry.StartWork(context.Background(), "request", telemetry.MaxCalls)
	require.NoError(t, queueClient.EnqueueObjectCleanup(ctx))
	require.NoError(t, queueClient.EnqueueObjectCleanup(ctx), "already queued")
	request.End()
	require.NoError(t, queueClient.EnqueueAliasBackfill(context.Background()))

	handled := make(chan trace.SpanContext, 2)
	mux := asynq.NewServeMux()
	mux.Use(traceTask)
	mux.HandleFunc(TypeObjectCleanup, func(ctx context.Context, _ *asynq.Task) error {
		handled <- trace.SpanContextFromContext(ctx)
		return nil
	})
	mux.HandleFunc(TypeAliasBackfill, func(ctx context.Context, _ *asynq.Task) error {
		handled <- trace.SpanContextFromContext(ctx)
		return asynq.SkipRetry
	})
	server := asynq.NewServer(asynq.RedisClientOpt{Addr: redisServer.Addr()}, asynq.Config{
		Concurrency: 1, Queues: map[string]int{QueueLow: 1}, LogLevel: asynq.FatalLevel,
	})
	require.NoError(t, server.Start(mux))
	for range 2 {
		select {
		case <-handled:
		case <-time.After(10 * time.Second):
			t.Fatal("task was not processed")
		}
	}
	server.Shutdown()

	spans := map[string][]sdktrace.ReadOnlySpan{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = append(spans[span.Name()], span)
	}
	enqueues := spans["enqueue "+TypeObjectCleanup]
	require.Len(t, enqueues, 2)
	assert.Equal(t, codes.Unset, enqueues[1].Status().Code, "a duplicate is not a failure")
	require.Len(t, spans["process "+TypeObjectCleanup], 1)
	cleanup := spans["process "+TypeObjectCleanup][0]
	assert.Equal(t, request.SpanContext().TraceID(), cleanup.SpanContext().TraceID())
	assert.Equal(t, enqueues[0].SpanContext().SpanID(), cleanup.Parent().SpanID())

	assert.Empty(t, spans["enqueue "+TypeAliasBackfill], "queued outside any trace")
	require.Len(t, spans["process "+TypeAliasBackfill], 1)
	backfill := spans["process "+TypeAliasBackfill][0]
	assert.False(t, backfill.Parent().IsValid())
	assert.Equal(t, codes.Error, backfill.Status().Code)
}
