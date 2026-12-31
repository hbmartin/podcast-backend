package telemetry

import (
	"context"
	"errors"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type querySpanKey struct{}

// DBTracer records Postgres queries as call spans. Query arguments are never
// recorded.
type DBTracer struct{}

var _ pgx.QueryTracer = DBTracer{}

func (DBTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !trace.SpanFromContext(ctx).IsRecording() {
		return ctx
	}
	name, attrs := describeQuery(data.SQL)
	ctx, span := StartCall(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	// The span in ctx can be the surrounding work when this query is not
	// recorded, so remember which span TraceQueryEnd may finish.
	return context.WithValue(ctx, querySpanKey{}, span)
}

func (DBTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if span, ok := ctx.Value(querySpanKey{}).(trace.Span); ok {
		End(span, data.Err)
	}
}

// describeQuery names a query after its sqlc name. Hand-written queries have
// none, so they are named after their first keyword and include their text.
func describeQuery(sql string) (string, []attribute.KeyValue) {
	system := attribute.String("db.system.name", "postgresql")
	if rest, ok := strings.CutPrefix(sql, "-- name: "); ok {
		name, _, _ := strings.Cut(rest, " ")
		return name, []attribute.KeyValue{system, attribute.String("db.query.summary", name)}
	}
	notLetter := func(r rune) bool { return !unicode.IsLetter(r) }
	keyword := strings.TrimLeftFunc(sql, notLetter)
	if end := strings.IndexFunc(keyword, notLetter); end >= 0 {
		keyword = keyword[:end]
	}
	if keyword == "" {
		keyword = "query"
	}
	return strings.ToUpper(keyword), []attribute.KeyValue{system, attribute.String("db.query.text", sql)}
}

// RedisHook records Redis commands as call spans. Only the command name is
// recorded, because keys and values can identify people.
type RedisHook struct{}

var _ redis.Hook = RedisHook{}

func (RedisHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (RedisHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		ctx, span := startRedisCall(ctx, strings.ToUpper(cmd.FullName()))
		err := next(ctx, cmd)
		endRedisCall(span, err)
		return err
	}
}

func (RedisHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		ctx, span := startRedisCall(ctx, "PIPELINE", attribute.Int("db.operation.batch.size", len(cmds)))
		err := next(ctx, cmds)
		endRedisCall(span, err)
		return err
	}
}

func startRedisCall(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	attrs = append(attrs, attribute.String("db.system.name", "redis"), attribute.String("db.operation.name", name))
	return StartCall(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

// endRedisCall treats redis.Nil as success: it only means the key is not set.
func endRedisCall(span trace.Span, err error) {
	if errors.Is(err, redis.Nil) {
		err = nil
	}
	End(span, err)
}
