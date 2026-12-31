package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// MaxCalls is the usual number of call spans recorded for one request or task.
// Some of them loop over thousands of rows, and a span for every query would
// cost more than it tells us.
const MaxCalls = 100

type callLimitKey struct{}

func tracer() trace.Tracer {
	return otel.Tracer("github.com/hbmartin/podcast-backend/telemetry")
}

func withCallLimit(ctx context.Context, maxCalls int64) context.Context {
	remaining := new(atomic.Int64)
	remaining.Store(maxCalls)
	return context.WithValue(ctx, callLimitKey{}, remaining)
}

// LimitCalls gives every request its own allowance of MaxCalls call spans.
func LimitCalls(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withCallLimit(r.Context(), MaxCalls)))
	})
}

var errPanicked = errors.New("panicked")

// StartWork begins a span for a unit of work, such as a task or a crawl, with
// its own allowance of call spans. Zero records the work without its calls.
func StartWork(ctx context.Context, name string, maxCalls int64, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return tracer().Start(withCallLimit(ctx, maxCalls), name, opts...)
}

// TraceWork runs one unit of work in a span with the usual allowance of call
// spans. The span is marked failed when the work returns an error or panics.
func TraceWork(ctx context.Context, name string, work func(context.Context) error, opts ...trace.SpanStartOption) error {
	ctx, span := StartWork(ctx, name, MaxCalls, opts...)
	err := errPanicked
	defer func() { End(span, err) }()
	err = work(ctx)
	return err
}

// StartCall begins a span for one call to another service. It records nothing
// outside traced work, so background polling does not create its own traces,
// or once the allowance of the surrounding work is used up.
func StartCall(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		return ctx, noop.Span{}
	}
	if remaining, ok := ctx.Value(callLimitKey{}).(*atomic.Int64); ok {
		if left := remaining.Add(-1); left < 0 {
			if left == -1 {
				parent.SetAttributes(attribute.Bool("podcast_backend.calls_truncated", true))
			}
			return ctx, noop.Span{}
		}
	}
	return tracer().Start(ctx, name, opts...)
}

// End finishes a span, marking it failed when err is not nil.
func End(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, describeError(err))
	}
	span.End()
}

// describeError keeps private data out of exported spans. Error messages often
// quote what they failed on: Postgres and Redis repeat stored values, and HTTP
// errors repeat URLs, which for a private feed contain the subscriber's access
// token. So only errors known to be safe are described, and any other is
// reduced to its Go type. The full message is still returned to the caller.
func describeError(err error) string {
	var (
		pgErr    *pgconn.PgError
		redisErr redis.Error
		timeout  interface{ Timeout() bool }
		dnsErr   *net.DNSError
		errno    syscall.Errno
	)
	switch {
	case errors.Is(err, errPanicked):
		return errPanicked.Error()
	case errors.As(err, &pgErr):
		return "SQLSTATE " + pgErr.Code
	case errors.As(err, &redisErr):
		code, _, _ := strings.Cut(redisErr.Error(), " ")
		return "redis " + code
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.As(err, &dnsErr):
		return "DNS lookup failed"
	case errors.As(err, &errno):
		return errno.Error()
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected EOF"
	default:
		return fmt.Sprintf("%T", rootCause(err))
	}
}

func rootCause(err error) error {
	for {
		var next error
		switch wrapper := err.(type) {
		case interface{ Unwrap() error }:
			next = wrapper.Unwrap()
		case interface{ Unwrap() []error }:
			if causes := wrapper.Unwrap(); len(causes) > 0 {
				next = causes[0]
			}
		}
		if next == nil {
			return err
		}
		err = next
	}
}
