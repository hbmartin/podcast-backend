package crawler

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCrawlFallsBackWhenPrimaryDateIsUnreadable(t *testing.T) {
	const enclosure = `<enclosure url="https://cdn.example.com/1.mp3" type="audio/mpeg" length="1"/>`
	rssFeed := func(dates string) string {
		return `<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:atom="http://www.w3.org/2005/Atom">` +
			`<channel><title>Show</title><item><guid>ep-1</guid>` + dates + enclosure + `</item></channel></rss>`
	}
	atomFeed := func(dates string) string {
		return `<feed xmlns="http://www.w3.org/2005/Atom"><title>Show</title><entry><id>ep-1</id>` + dates +
			`<link rel="enclosure" href="https://cdn.example.com/1.mp3" type="audio/mpeg" length="1"/></entry></feed>`
	}
	primary := time.Date(2026, time.January, 2, 15, 4, 5, 0, time.UTC)
	fallback := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		feed string
		want *time.Time
	}{
		{"rss dc:date", rssFeed(`<pubDate>unknown</pubDate><dc:date>2026-12-01T12:00:00Z</dc:date>`), &fallback},
		{"rss atom:published", rssFeed(`<pubDate>unknown</pubDate><atom:published>2026-12-01T12:00:00Z</atom:published>`), &fallback},
		{"atom updated", atomFeed(`<published>unknown</published><updated>2026-12-01T12:00:00Z</updated>`), &fallback},
		{"rss readable date wins", rssFeed(`<pubDate>Fri, 02 Jan 2026 15:04:05 GMT</pubDate><dc:date>2026-12-01T12:00:00Z</dc:date>`), &primary},
		{"atom readable date wins", atomFeed(`<published>2026-01-02T15:04:05Z</published><updated>2026-12-01T12:00:00Z</updated>`), &primary},
		{"rss date before an empty one", rssFeed(`<pubDate>Fri, 02 Jan 2026 15:04:05 GMT</pubDate><pubDate/>`), &primary},
		{"rss date before an empty one beats dc:date", rssFeed(`<pubDate>Fri, 02 Jan 2026 15:04:05 GMT</pubDate><pubDate/><dc:date>2026-12-01T12:00:00Z</dc:date>`), &primary},
		{"no readable date", rssFeed(`<pubDate>unknown</pubDate>`), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "feed.xml")
			assert.NoError(t, os.WriteFile(file, []byte(tt.feed), 0o600))
			store := newCatalogFake()
			c := &Crawler{DB: store, Fetcher: &fixtureFetcher{file: file}}

			podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
			assert.NoError(t, err)

			episode, ok := store.episodes[EpisodeUUID(podcast.Uuid, "ep-1")]
			if !assert.True(t, ok, "episode was ingested") {
				return
			}
			if tt.want == nil {
				assert.Nil(t, episode.PublishedAt)
				return
			}
			if assert.NotNil(t, episode.PublishedAt) {
				assert.True(t, tt.want.Equal(*episode.PublishedAt), "got %s", episode.PublishedAt)
			}
		})
	}
}
