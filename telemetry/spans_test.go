package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	return recorder
}

func spanNames(spans []sdktrace.ReadOnlySpan) []string {
	names := make([]string, len(spans))
	for i, span := range spans {
		names[i] = span.Name()
	}
	return names
}

func attributes(span sdktrace.ReadOnlySpan) map[string]any {
	values := map[string]any{}
	for _, attr := range span.Attributes() {
		values[string(attr.Key)] = attr.Value.AsInterface()
	}
	return values
}

func runQuery(ctx context.Context, sql string, err error, args ...any) {
	ctx = DBTracer{}.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: sql, Args: args})
	DBTracer{}.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: err})
}

func TestDBTracerNamesQueriesWithoutArguments(t *testing.T) {
	recorder := recordSpans(t)
	ctx, work := StartWork(context.Background(), "work", MaxCalls)
	runQuery(ctx, "-- name: GetUserByEmail :one\nSELECT id FROM users WHERE email = $1", nil, "ada@example.com")
	runQuery(ctx, "\n\t\tWITH due AS (SELECT 1) SELECT * FROM due WHERE id=$1", nil, "ada@example.com")
	runQuery(ctx, "INSERT INTO users(email) VALUES ($1)", &pgconn.PgError{
		Code: "23505", Message: "duplicate key", Detail: "Key (email)=(ada@example.com) already exists.",
	}, "ada@example.com")
	work.End()

	spans := recorder.Ended()
	require.Equal(t, []string{"GetUserByEmail", "WITH", "INSERT", "work"}, spanNames(spans))
	assert.Equal(t, map[string]any{"db.system.name": "postgresql", "db.query.summary": "GetUserByEmail"}, attributes(spans[0]))
	assert.Equal(t, codes.Error, spans[2].Status().Code)
	assert.Equal(t, "SQLSTATE 23505", spans[2].Status().Description)
	for _, span := range spans[:3] {
		assert.Equal(t, work.SpanContext().SpanID(), span.Parent().SpanID())
		assert.NotContains(t, fmt.Sprint(attributes(span), span.Status()), "ada@example.com")
	}
}

func TestRedisHookRecordsOnlyCommandNames(t *testing.T) {
	recorder := recordSpans(t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	client.AddHook(RedisHook{})

	ctx, work := StartWork(context.Background(), "work", MaxCalls)
	require.NoError(t, client.Set(ctx, "secret-key", "secret-value", 0).Err())
	require.ErrorIs(t, client.Get(ctx, "secret-missing").Err(), redis.Nil)
	require.Error(t, client.LPush(ctx, "secret-key", "secret-value").Err())
	_, err := client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Get(ctx, "secret-key")
		pipe.Del(ctx, "secret-key")
		return nil
	})
	require.NoError(t, err)
	work.End()

	// go-redis also sets up each new connection with a pipeline, so look spans
	// up by name; the last pipeline is the one above.
	calls := map[string]sdktrace.ReadOnlySpan{}
	for _, span := range recorder.Ended() {
		assert.NotContains(t, fmt.Sprint(span.Name(), attributes(span), span.Status()), "secret")
		calls[span.Name()] = span
	}
	for _, name := range []string{"SET", "GET", "LPUSH", "PIPELINE"} {
		require.Contains(t, calls, name)
	}
	assert.Equal(t, codes.Unset, calls["GET"].Status().Code, "a missing key is not a failure")
	assert.Equal(t, "redis WRONGTYPE", calls["LPUSH"].Status().Description)
	assert.Equal(t, int64(2), attributes(calls["PIPELINE"])["db.operation.batch.size"])
}

func TestCallsOutsideWorkAreNotRecorded(t *testing.T) {
	recorder := recordSpans(t)

	runQuery(context.Background(), "SELECT 1", nil)
	_, span := StartCall(context.Background(), "call")
	End(span, nil)

	assert.Empty(t, recorder.Started())
}

func TestCallsAreLimitedPerUnitOfWork(t *testing.T) {
	recorder := recordSpans(t)
	outerCtx, outer := StartWork(context.Background(), "outer", 2)
	for range 5 {
		runQuery(outerCtx, "SELECT 1", nil)
	}
	innerCtx, inner := StartWork(outerCtx, "inner", 1)
	runQuery(innerCtx, "SELECT 1", nil)
	inner.End()
	require.True(t, outer.IsRecording(), "a skipped call must not end the surrounding span")
	outer.End()

	spans := recorder.Ended()
	require.Equal(t, []string{"SELECT", "SELECT", "SELECT", "inner", "outer"}, spanNames(spans))
	assert.NotContains(t, attributes(spans[3]), "podcast_backend.calls_truncated")
	assert.Equal(t, true, attributes(spans[4])["podcast_backend.calls_truncated"])
}

func TestLimitCallsKeepsRequestRoute(t *testing.T) {
	recorder := recordSpans(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(_ http.ResponseWriter, r *http.Request) {
		for range MaxCalls + 1 {
			runQuery(r.Context(), "SELECT 1", nil)
		}
	})
	handler := LimitCalls(otelhttp.NewHandler(mux, "server"))
	for range 2 {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/42", nil))
	}

	spans := recorder.Ended()
	require.Len(t, spans, 2*(MaxCalls+1), "each request has its own allowance")
	assert.Equal(t, "GET /items/{id}", spans[len(spans)-1].Name())
}

func TestTraceWorkMarksFailures(t *testing.T) {
	recorder := recordSpans(t)

	require.NoError(t, TraceWork(context.Background(), "ok", func(context.Context) error { return nil }))
	require.Error(t, TraceWork(context.Background(), "failed", func(context.Context) error { return errors.New("boom") }))
	assert.PanicsWithValue(t, "secret", func() {
		_ = TraceWork(context.Background(), "panicked", func(context.Context) error { panic("secret") })
	})

	spans := recorder.Ended()
	require.Len(t, spans, 3)
	assert.Equal(t, sdktrace.Status{Code: codes.Unset}, spans[0].Status())
	assert.Equal(t, sdktrace.Status{Code: codes.Error, Description: "*errors.errorString"}, spans[1].Status())
	assert.Equal(t, sdktrace.Status{Code: codes.Error, Description: "panicked"}, spans[2].Status())
}

func TestDescribeErrorKeepsPrivateDataOut(t *testing.T) {
	getURL := func(cause error) error {
		return fmt.Errorf("fetch: %w", &url.Error{Op: "Get", URL: "https://feeds.example.com/private?token=secret", Err: cause})
	}
	tests := map[string]struct {
		err  error
		want string
	}{
		"unknown":     {err: errors.New("secret"), want: "*errors.errorString"},
		"unknown URL": {err: getURL(fmt.Errorf("failed to parse Location header %q", "/feed?token=secret")), want: "*errors.errorString"},
		"joined":      {err: errors.Join(getURL(syscall.ECONNREFUSED), errors.New("secret")), want: "connection refused"},
		"dial":        {err: getURL(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), want: "connection refused"},
		"DNS":         {err: getURL(&net.DNSError{Err: "no such host", Name: "secret", IsNotFound: true}), want: "DNS lookup failed"},
		"DNS timeout": {err: getURL(&net.DNSError{Err: "timeout", Name: "secret", IsTimeout: true}), want: "timeout"},
		"deadline":    {err: getURL(context.DeadlineExceeded), want: "timeout"},
		"canceled":    {err: getURL(context.Canceled), want: "canceled"},
		"cut off":     {err: getURL(io.ErrUnexpectedEOF), want: "unexpected EOF"},
		"Postgres":    {err: fmt.Errorf("save: %w", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax for type uuid: "secret"`}), want: "SQLSTATE 22P02"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, describeError(tt.err))
		})
	}
}
