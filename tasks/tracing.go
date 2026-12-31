package tasks

import (
	"context"

	"github.com/hibiken/asynq"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/hbmartin/podcast-backend/telemetry"
)

// traceHeaders carries the current trace to the worker that runs the task. It
// leaves out baggage, which callers of the API can set to anything.
func traceHeaders(ctx context.Context) map[string]string {
	headers := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, headers)
	return headers
}

// traceTask records each task as a span. A task queued by a traced request
// joins that request's trace; any other task starts its own.
func traceTask(next asynq.Handler) asynq.Handler {
	return asynq.HandlerFunc(func(ctx context.Context, task *asynq.Task) error {
		queue, _ := asynq.GetQueueName(ctx)
		retries, _ := asynq.GetRetryCount(ctx)
		ctx = propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier(task.Headers()))
		return telemetry.TraceWork(ctx, "process "+task.Type(), func(ctx context.Context) error {
			return next.ProcessTask(ctx, task)
		}, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(
			attribute.String("messaging.system", "asynq"),
			attribute.String("messaging.destination.name", queue),
			attribute.Int("messaging.asynq.retry_count", retries),
		))
	})
}
