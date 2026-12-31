package crawler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestCrawlIsTracedWithoutTheFeedURL(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	fixture, err := os.ReadFile("testdata/feed.xml")
	require.NoError(t, err)
	const slowBody = 50 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			panic(http.ErrAbortHandler)
		}
		if r.URL.Path == "/bad-redirect" {
			w.Header().Set("Location", "http://[broken/feed?token=secret")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(slowBody)
		_, _ = w.Write(fixture)
	}))
	defer server.Close()
	c := &Crawler{DB: newCatalogFake(), Fetcher: NewHTTPFetcher(true)}

	_, err = c.EnsurePodcast(context.Background(), server.URL+"/feed?token=secret")
	require.NoError(t, err)
	for _, path := range []string{"/drop", "/bad-redirect"} {
		_, err = c.EnsurePodcast(context.Background(), server.URL+path+"?token=secret")
		require.ErrorContains(t, err, "secret", "the error itself holds the URL")
	}

	spans := recorder.Ended()
	names := make([]string, len(spans))
	for i, span := range spans {
		names[i] = span.Name()
		assert.NotContains(t, fmt.Sprint(span.Attributes(), span.Status(), span.Events()), "secret")
	}
	require.Equal(t, []string{"fetch feed", "store episodes", "crawl podcast", "fetch feed", "crawl podcast", "fetch feed", "crawl podcast"}, names)
	fetch, crawl := spans[0], spans[2]
	assert.Equal(t, crawl.SpanContext().SpanID(), fetch.Parent().SpanID())
	assert.GreaterOrEqual(t, fetch.EndTime().Sub(fetch.StartTime()), slowBody, "downloading the body is part of the fetch")
	got := map[string]any{}
	for _, attr := range fetch.Attributes() {
		got[string(attr.Key)] = attr.Value.AsInterface()
	}
	assert.Equal(t, map[string]any{
		"server.address": "127.0.0.1", "http.response.status_code": int64(200), "feed.size_bytes": int64(len(fixture)),
	}, got)
	assert.Equal(t, sdktrace.Status{Code: codes.Error, Description: "unexpected EOF"}, spans[3].Status())
	assert.Equal(t, codes.Error, spans[4].Status().Code)
}
