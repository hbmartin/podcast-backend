package crawler

import (
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/mmcdole/gofeed/atom"
	"github.com/mmcdole/gofeed/rss"
)

// newFeedParser returns a gofeed parser that still uses an item's secondary
// date when its primary one is unreadable. gofeed only consults the secondary
// date when the primary is absent, so an unreadable one would leave the episode
// undated and hide it from incremental refreshes.
func newFeedParser() *gofeed.Parser {
	parser := gofeed.NewParser()
	parser.RSSTranslator = &rssTranslator{}
	parser.AtomTranslator = &atomTranslator{}
	return parser
}

type rssTranslator struct{ gofeed.DefaultRSSTranslator }

func (t *rssTranslator) Translate(feed any) (*gofeed.Feed, error) {
	if parsed, ok := feed.(*rss.Feed); ok {
		for _, item := range parsed.Items {
			if item.PubDateParsed == nil {
				item.PubDate = ""
			} else if item.PubDate == "" {
				// An empty duplicate pubDate clears the text but not the date
				// parsed from the first one. gofeed ignores a date without text.
				item.PubDate = item.PubDateParsed.Format(time.RFC1123Z)
			}
		}
	}
	return t.DefaultRSSTranslator.Translate(feed)
}

type atomTranslator struct{ gofeed.DefaultAtomTranslator }

func (t *atomTranslator) Translate(feed any) (*gofeed.Feed, error) {
	if parsed, ok := feed.(*atom.Feed); ok {
		for _, entry := range parsed.Entries {
			if entry.PublishedParsed == nil {
				entry.Published = ""
			}
		}
	}
	return t.DefaultAtomTranslator.Translate(feed)
}
