package crawler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/hbmartin/podcast-backend/db"

	"github.com/jackc/pgx/v5"
	"github.com/mmcdole/gofeed"
	"github.com/stretchr/testify/assert"
)

// catalogFake is an in-memory db.Store covering the catalog queries the
// crawler uses.
type catalogFake struct {
	db.Store

	nextID        int64
	podcasts      map[string]*db.Podcast // by uuid
	episodes      map[string]db.UpsertEpisodeParams
	subscribers   map[string]bool
	findPersonErr error
}

func newCatalogFake() *catalogFake {
	return &catalogFake{
		podcasts:    map[string]*db.Podcast{},
		episodes:    map[string]db.UpsertEpisodeParams{},
		subscribers: map[string]bool{},
	}
}

func (f *catalogFake) CreatePodcastPending(ctx context.Context, arg db.CreatePodcastPendingParams) (db.Podcast, error) {
	if existing, ok := f.podcasts[arg.Uuid]; ok {
		return *existing, nil
	}
	f.nextID++
	podcast := &db.Podcast{ID: f.nextID, Uuid: arg.Uuid, FeedUrl: arg.FeedUrl, RefreshStatus: "pending"}
	f.podcasts[arg.Uuid] = podcast
	return *podcast, nil
}

func (f *catalogFake) GetPodcastByUUID(ctx context.Context, uuid string) (db.Podcast, error) {
	if podcast, ok := f.podcasts[uuid]; ok {
		return *podcast, nil
	}
	return db.Podcast{}, pgx.ErrNoRows
}

func (f *catalogFake) GetPodcastByFeedURL(ctx context.Context, feedURL string) (db.Podcast, error) {
	for _, podcast := range f.podcasts {
		if podcast.FeedUrl == feedURL {
			return *podcast, nil
		}
	}
	return db.Podcast{}, pgx.ErrNoRows
}

func (f *catalogFake) PodcastHasSubscribers(ctx context.Context, podcastUuid string) (bool, error) {
	return f.subscribers[podcastUuid], nil
}

func (f *catalogFake) UpsertEpisodeAlias(ctx context.Context, arg db.UpsertEpisodeAliasParams) error {
	return nil
}

func (f *catalogFake) UpsertEpisode(ctx context.Context, arg db.UpsertEpisodeParams) error {
	f.episodes[arg.Uuid] = arg
	return nil
}

func (f *catalogFake) FindPersonByAlias(ctx context.Context, aliasFolded string) (db.Person, error) {
	if f.findPersonErr != nil {
		return db.Person{}, f.findPersonErr
	}
	return db.Person{}, pgx.ErrNoRows
}

func (f *catalogFake) UpdatePodcastCrawlSuccess(ctx context.Context, arg db.UpdatePodcastCrawlSuccessParams) error {
	for _, podcast := range f.podcasts {
		if podcast.ID == arg.ID {
			podcast.Title = arg.Title
			podcast.Author = arg.Author
			podcast.Description = arg.Description
			podcast.ImageUrl = arg.ImageUrl
			podcast.WebsiteUrl = arg.WebsiteUrl
			podcast.Category = arg.Category
			podcast.Language = arg.Language
			podcast.ShowType = arg.ShowType
			podcast.IsExplicit = arg.IsExplicit
			podcast.FeedEtag = arg.FeedEtag
			podcast.FeedLastModified = arg.FeedLastModified
			podcast.LatestEpisodeUuid = arg.LatestEpisodeUuid
			podcast.LatestEpisodePublished = arg.LatestEpisodePublished
			podcast.ContentModifiedMs = arg.ContentModifiedMs
			podcast.NextRefreshAt = arg.NextRefreshAt
			podcast.RefreshStatus = "ok"
			podcast.RefreshError = ""
		}
	}
	return nil
}

func (f *catalogFake) UpdatePodcastCrawlNotModified(ctx context.Context, arg db.UpdatePodcastCrawlNotModifiedParams) error {
	for _, podcast := range f.podcasts {
		if podcast.ID == arg.ID {
			podcast.NextRefreshAt = arg.NextRefreshAt
		}
	}
	return nil
}

func (f *catalogFake) UpdatePodcastCrawlFailure(ctx context.Context, arg db.UpdatePodcastCrawlFailureParams) error {
	for _, podcast := range f.podcasts {
		if podcast.ID == arg.ID {
			if podcast.RefreshStatus != "ok" {
				podcast.RefreshStatus = "failed"
			}
			podcast.RefreshError = arg.RefreshError
			podcast.NextRefreshAt = arg.NextRefreshAt
		}
	}
	return nil
}

// fixtureFetcher serves canned feed documents.
type fixtureFetcher struct {
	file        string
	notModified bool
	err         error
	calls       int
	gotETag     string
	gotLastMod  string
}

func (f *fixtureFetcher) Fetch(ctx context.Context, url string, etag string, lastModified string) (*FetchResult, error) {
	f.calls++
	f.gotETag = etag
	f.gotLastMod = lastModified
	if f.err != nil {
		return nil, f.err
	}
	if f.notModified {
		return &FetchResult{NotModified: true}, nil
	}
	body, err := os.Open(f.file)
	if err != nil {
		return nil, err
	}
	return &FetchResult{Body: body, ETag: `"etag-1"`, LastModified: "Mon, 01 Jan 2024 10:00:00 GMT"}, nil
}

var _ io.ReadCloser = (*os.File)(nil)

func TestUUIDDeterminism(t *testing.T) {
	a := PodcastUUID("https://Example.com/feed.xml")
	b := PodcastUUID("https://example.com/feed.xml/")
	c := PodcastUUID("https://example.com/other.xml")

	assert.Equal(t, a, b, "host case and trailing slash are canonicalized")
	assert.NotEqual(t, a, c)

	e1 := EpisodeUUID(a, "guid-1")
	e2 := EpisodeUUID(a, "guid-1")
	e3 := EpisodeUUID(a, "guid-2")
	assert.Equal(t, e1, e2)
	assert.NotEqual(t, e1, e3)
}

func TestEnsurePodcastCrawlsAndParses(t *testing.T) {
	store := newCatalogFake()
	c := &Crawler{DB: store, Fetcher: &fixtureFetcher{file: "testdata/feed.xml"}}

	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)

	assert.Equal(t, "ok", podcast.RefreshStatus)
	assert.Equal(t, "Test Show", podcast.Title)
	assert.Equal(t, "Test Author", podcast.Author)
	assert.Equal(t, "serial", podcast.ShowType)
	assert.True(t, podcast.IsExplicit)
	assert.Equal(t, `"etag-1"`, podcast.FeedEtag)
	assert.Greater(t, podcast.ContentModifiedMs, int64(0))

	// two of three items have enclosures
	assert.Len(t, store.episodes, 2)

	ep2uuid := EpisodeUUID(podcast.Uuid, "ep-guid-2")
	episode, ok := store.episodes[ep2uuid]
	assert.True(t, ok)
	assert.Equal(t, "Episode Two", episode.Title)
	assert.Equal(t, "https://cdn.example.com/ep2.mp3", episode.AudioUrl)
	assert.Equal(t, int64(123456), episode.FileSize)
	assert.Equal(t, int32(3723), episode.DurationSecs, "1:02:03 in seconds")
	assert.Equal(t, "full", episode.EpisodeType)
	assert.Equal(t, int32(1), episode.Season)
	assert.Equal(t, int32(2), episode.Number)
	assert.Equal(t, "<p>Show notes for two</p>", episode.ShowNotes)

	// latest episode is the newest by pubDate
	assert.Equal(t, ep2uuid, *podcast.LatestEpisodeUuid)

	// idempotent: ensure again returns without recrawl
	again, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)
	assert.Equal(t, podcast.Uuid, again.Uuid)
}

func TestCrawlGuidFallsBackToEnclosureURL(t *testing.T) {
	store := newCatalogFake()
	c := &Crawler{DB: store, Fetcher: &fixtureFetcher{file: "testdata/no_guids.xml"}}

	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/noguid.xml")
	assert.NoError(t, err)

	expected := EpisodeUUID(podcast.Uuid, "https://cdn.example.com/only.mp3")
	_, ok := store.episodes[expected]
	assert.True(t, ok)
}

func TestCrawlNotModifiedOnlyReschedules(t *testing.T) {
	store := newCatalogFake()
	fetcher := &fixtureFetcher{file: "testdata/feed.xml"}
	c := &Crawler{DB: store, Fetcher: fetcher}

	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)

	fetcher.notModified = true
	before := len(store.episodes)
	assert.NoError(t, c.Crawl(context.Background(), podcast))
	assert.Equal(t, before, len(store.episodes))
	// conditional headers were sent
	assert.Equal(t, `"etag-1"`, fetcher.gotETag)
}

func TestCrawlFailureRecordsAndBacksOff(t *testing.T) {
	store := newCatalogFake()
	fetcher := &fixtureFetcher{err: errors.New("connection refused")}
	c := &Crawler{DB: store, Fetcher: fetcher}

	_, err := c.EnsurePodcast(context.Background(), "https://example.com/down.xml")
	assert.Error(t, err)

	uuid := PodcastUUID("https://example.com/down.xml")
	podcast := store.podcasts[uuid]
	assert.Equal(t, "failed", podcast.RefreshStatus)
	assert.Contains(t, podcast.RefreshError, "connection refused")
	assert.True(t, podcast.NextRefreshAt.After(time.Now().Add(time.Hour)))

	// Repeated sync updates must not turn a recorded backoff into an immediate
	// outbound retry storm, and callers must be able to tell the suppressed
	// retry apart from a healthy row.
	retried, retryErr := c.EnsurePodcast(context.Background(), "https://example.com/down.xml")
	assert.ErrorIs(t, retryErr, ErrRefreshBackoff)
	assert.Equal(t, podcast.Uuid, retried.Uuid)
	assert.Equal(t, 1, fetcher.calls)
}

type fixedBodyFetcher struct {
	body io.ReadCloser
}

func (f *fixedBodyFetcher) Fetch(context.Context, string, string, string) (*FetchResult, error) {
	return &FetchResult{Body: f.body}, nil
}

func TestCrawlRejectsOversizedFeedBody(t *testing.T) {
	store := newCatalogFake()
	body := io.NopCloser(io.LimitReader(zeroReader{}, maxFeedBodyBytes+1))
	c := &Crawler{DB: store, Fetcher: &fixedBodyFetcher{body: body}}

	_, err := c.EnsurePodcast(context.Background(), "https://example.com/oversized.xml")

	assert.ErrorContains(t, err, "feed body exceeds")
	podcast := store.podcasts[PodcastUUID("https://example.com/oversized.xml")]
	assert.Equal(t, "failed", podcast.RefreshStatus)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestSubscribedRefreshCadence(t *testing.T) {
	store := newCatalogFake()
	fetcher := &fixtureFetcher{file: "testdata/feed.xml"}
	c := &Crawler{DB: store, Fetcher: fetcher}

	uuid := PodcastUUID("https://example.com/feed.xml")
	store.subscribers[uuid] = true

	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)

	// subscribed feeds re-crawl within ~an hour, not a day
	assert.True(t, podcast.NextRefreshAt.Before(time.Now().Add(2*time.Hour)))
}

func TestEnsurePodcastRejectsInvalidURL(t *testing.T) {
	c := &Crawler{DB: newCatalogFake(), Fetcher: &fixtureFetcher{}}

	_, err := c.EnsurePodcast(context.Background(), "not a url")
	assert.Error(t, err)
}

func TestCrawlNotifiesNewEpisodes(t *testing.T) {
	store := newCatalogFake()
	fetcher := &fixtureFetcher{file: "testdata/feed.xml"}

	var notifiedPodcast string
	var notifiedEpisodes []string
	calls := 0
	c := &Crawler{DB: store, Fetcher: fetcher, OnNewEpisodes: func(_ context.Context, podcastUuid string, episodeUuids []string) {
		calls++
		notifiedPodcast = podcastUuid
		notifiedEpisodes = episodeUuids
	}}

	// first crawl ingests the backlog without notifying anyone
	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)
	assert.Equal(t, 0, calls)

	// feed gains a newer episode: exactly that one is announced
	fetcher.file = "testdata/feed_updated.xml"
	podcast, err = store.GetPodcastByUUID(context.Background(), podcast.Uuid)
	assert.NoError(t, err)
	assert.NoError(t, c.Crawl(context.Background(), podcast))

	assert.Equal(t, 1, calls)
	assert.Equal(t, podcast.Uuid, notifiedPodcast)
	assert.Equal(t, []string{EpisodeUUID(podcast.Uuid, "ep-guid-4")}, notifiedEpisodes)

	// an unchanged re-crawl stays quiet
	podcast, err = store.GetPodcastByUUID(context.Background(), podcast.Uuid)
	assert.NoError(t, err)
	assert.NoError(t, c.Crawl(context.Background(), podcast))
	assert.Equal(t, 1, calls)
}

func TestCrawlPersonIngestFailureStillAdvancesSchedule(t *testing.T) {
	store := newCatalogFake()
	store.findPersonErr = errors.New("person index unavailable")
	feedURL := "https://example.com/people.xml"
	podcast := db.Podcast{ID: 1, Uuid: PodcastUUID(feedURL), FeedUrl: feedURL, RefreshStatus: "ok"}
	store.podcasts[podcast.Uuid] = &podcast

	body := io.NopCloser(bytes.NewBufferString(`<?xml version="1.0"?>
<rss version="2.0" xmlns:podcast="https://podcastindex.org/namespace/1.0">
  <channel><title>People Show</title>
    <item><title>Episode</title><guid>person-ep</guid>
      <pubDate>Mon, 01 Jan 2024 10:00:00 GMT</pubDate>
      <enclosure url="https://cdn.example.com/person.mp3" type="audio/mpeg" length="1"/>
      <podcast:person role="host">Ada Lovelace</podcast:person>
    </item>
  </channel>
</rss>`))
	c := &Crawler{DB: store, Fetcher: &fixedBodyFetcher{body: body}}

	err := c.Crawl(context.Background(), podcast)

	assert.NoError(t, err)
	assert.Equal(t, "ok", store.podcasts[podcast.Uuid].RefreshStatus)
	assert.True(t, store.podcasts[podcast.Uuid].NextRefreshAt.After(time.Now()))
	assert.Len(t, store.episodes, 1, "episode ingestion still succeeds")
}

func TestCrawlParsesTranscriptsAndChapters(t *testing.T) {
	store := newCatalogFake()
	c := &Crawler{DB: store, Fetcher: &fixtureFetcher{file: "testdata/feed.xml"}}

	podcast, err := c.EnsurePodcast(context.Background(), "https://example.com/feed.xml")
	assert.NoError(t, err)

	// Episode Two carries podcast:transcript + podcast:chapters tags; only
	// client-renderable transcript formats survive ingest
	ep2 := store.episodes[EpisodeUUID(podcast.Uuid, "ep-guid-2")]
	assert.JSONEq(t,
		`[{"url":"https://cdn.example.com/ep2.vtt","type":"text/vtt","language":"en"},
		  {"url":"https://cdn.example.com/ep2.srt","type":"application/srt"}]`,
		string(ep2.Transcripts))
	assert.Equal(t, "https://cdn.example.com/ep2-chapters.json", ep2.ChaptersUrl)

	// Episode One has neither: valid empty JSON, not NULL
	ep1 := store.episodes[EpisodeUUID(podcast.Uuid, "ep-guid-1")]
	assert.Equal(t, "[]", string(ep1.Transcripts))
	assert.Empty(t, ep1.ChaptersUrl)
}

func TestItemTranscriptsCaseInsensitiveType(t *testing.T) {
	raw := []byte(`<?xml version="1.0"?>
<rss version="2.0" xmlns:podcast="https://podcastindex.org/namespace/1.0"><channel><title>x</title>
  <item>
    <title>ep</title><guid>g1</guid>
    <enclosure url="https://cdn/e.mp3" length="1" type="audio/mpeg"/>
    <podcast:transcript url="https://cdn/e.vtt" type="Text/VTT"/>
  </item>
</channel></rss>`)
	feed, err := gofeed.NewParser().Parse(bytes.NewReader(raw))
	assert.NoError(t, err)

	got := itemTranscripts(feed.Items[0])
	assert.JSONEq(t, `[{"url":"https://cdn/e.vtt","type":"text/vtt"}]`, string(got), "MIME type matching is case-insensitive, stored normalized")
}
