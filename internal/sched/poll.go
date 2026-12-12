package sched

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/fetch"
	"github.com/giacomomicoli/feedreader/internal/parse"
	"github.com/giacomomicoli/feedreader/internal/safeurl"
	"github.com/giacomomicoli/feedreader/internal/store"
)

// maxErrorRunes bounds the last_error message stored for a feed; it is shown
// in the feed status view, not meant to be a full log line.
const maxErrorRunes = 200

// errNoResult guards against a Fetcher that returns neither a result nor an
// error.
var errNoResult = errors.New("fetch returned no response")

// poll fetches one feed and records the outcome:
//
//   - 304: last fetch time, error count reset, next poll in one interval
//     (raised by the <ttl> stored from the last document and max-age);
//   - 200: the document is parsed and its entries upserted, new ones
//     unread; validators and feed metadata are refreshed. With transcripts
//     on, the new entries of a YouTube feed have their transcripts queued
//     and RunTranscripts is woken (see RunTranscripts);
//   - after a stored 304 or 200, a YouTube channel feed (in any mode, see
//     mode.go) that still has no icon gets its channel's avatar (see
//     backfillAvatar);
//   - 301/308 ending in a 304 or a parseable feed: the stored URL follows
//     the permanent redirect (kept when another feed already uses the new
//     URL). A redirect to anything else is recorded as that failure and the
//     stored URL is kept, so a parked domain or a maintenance page cannot
//     replace the feed's address for good;
//   - a YouTube channel's feed (in any mode) answering 404 or 5xx, with
//     FR_YOUTUBE_FALLBACK on: its videos are read from YouTube's web API
//     instead, in this poll (see fallback.go and pollFallback), and stored
//     as a 200 would store them, the feed's validators kept. When that
//     fails too, the feed's own failure is recorded as below;
//   - anything else (HTTP error status, network, size cap, redirect loop,
//     unparseable or non-feed body): error_count++ and last_error, with the
//     next poll delayed by failureDelay: a quick retry after a first
//     failure, exponential backoff from the second in a row (one interval
//     at most for a YouTube feed answering 404 or 5xx, see cappedFailure).
//     Entries are never touched.
//
// A pending subscription (store.Feed.InitialPending) stores its first
// document as an initial add: newest config.InitialUnread unread, the rest
// read.
//
// In every case the next poll is at the feed's next digest ingestion time
// instead when that comes first (see digest.go and ingestAfterPoll), except
// that it is never earlier than a Retry-After allows.
//
// Every poll whose outcome is stored logs one info line (see logPolled), so
// the log shows each check of a feed even when nothing changed. A failed
// poll logs a warning instead (see recordFailure), before its outcome is
// stored, so the warning is logged even when that outcome is not.
//
// A fetch cut short by ctx (shutdown) records and logs nothing. Nothing is
// recorded either for a feed that was unsubscribed while it was being
// fetched, even when a new subscription has taken its id (see writeFeed),
// and its poll logs no "polled feed" line; a failed fetch of it still logs
// its warning. poll returns a non-zero time when the outcome could not be
// stored; see outcome.holdUntil.
//
// poll is a scheduled poll; pollWith polls on behalf of a Refresh click.
func (s *Scheduler) poll(ctx context.Context, f store.Feed) (holdUntil time.Time) {
	return s.pollWith(ctx, f, nil)
}

// pollWith is poll, as a manual fetch when manual is not nil: a failure is
// then recorded without counting it (see recordFailure). Success is the
// same either way.
func (s *Scheduler) pollWith(ctx context.Context, f store.Feed, manual *manualRefresh) (holdUntil time.Time) {
	base := s.baseInterval(f)
	started := s.now()
	res, err := s.fetcher.Fetch(ctx, fetch.Request{
		URL:          f.URL,
		ETag:         f.ETag,
		LastModified: f.LastModified,
		Accept:       fetch.FeedAccept,
	})
	if ctx.Err() != nil {
		return time.Time{} // our own shutdown, not the feed's fault
	}
	fetchedAt := s.now()
	took := fetchedAt.Sub(started)
	if err == nil && res == nil {
		err = errNoResult
	}
	if err != nil {
		if hold, done := s.pollFallback(ctx, f, manual, started, base, err); done {
			return hold
		}
		return s.recordFailure(ctx, f, manual, started, fetchedAt, base, err)
	}

	redirected := res.PermanentURL != "" && res.PermanentURL != f.URL
	if res.NotModified {
		// The new location accepted the stored validators: same feed.
		if redirected {
			f.URL = s.followPermanentRedirect(ctx, f, res.PermanentURL)
		}
		regular := fetchedAt.Add(withHints(base, storedTTL(f), res.MaxAge))
		next, scheduled, err := s.storeOutcome(ctx, f, started, regular, func(scheduled time.Time) error {
			return s.st.RecordNotModified(ctx, f.ID, fetchedAt, scheduled)
		})
		if err == nil {
			s.logPolled(f, res.StatusCode, 0, took, scheduled)
			s.backfillAvatar(ctx, f)
		}
		return s.checkStored(ctx, f, next, err)
	}

	doc, err := parse.Parse(res.Body, res.ContentType, cmp.Or(res.FinalURL, f.URL))
	if err != nil {
		err = fmt.Errorf("%w: %w", errParseFeed, err)
		if redirected {
			err = fmt.Errorf("moved permanently to %s: %w", redact(res.PermanentURL), err)
		}
		return s.recordFailure(ctx, f, manual, started, fetchedAt, base, err)
	}
	if redirected {
		f.URL = s.followPermanentRedirect(ctx, f, res.PermanentURL)
	}
	regular := fetchedAt.Add(withHints(base, doc.TTL, res.MaxAge))
	// A pending subscription's first success is stored as an initial add,
	// which never queues transcripts; the store checks that too, in the
	// write's transaction.
	queueTranscripts := s.cfg.Transcripts && f.Kind == store.KindYouTube && !f.InitialPending
	var inserted int
	next, scheduled, err := s.storeOutcome(ctx, f, started, regular, func(scheduled time.Time) (err error) {
		inserted, err = s.st.RecordFetchSuccess(ctx, store.FetchSuccess{
			FeedID:        f.ID,
			FetchedAt:     fetchedAt,
			NextFetchAt:   scheduled,
			ETag:          res.ETag,
			LastModified:  res.LastModified,
			TTLSec:        ttlSec(doc.TTL),
			SiteURL:       doc.SiteURL,
			IconURL:       doc.IconURL,
			OriginalTitle: doc.Title,
			Entries:       newEntries(doc.Entries, fetchedAt),
			// Applied only while the feed is a pending subscription.
			InitialUnread:    config.InitialUnread,
			QueueTranscripts: queueTranscripts,
		})
		return err
	})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, store.ErrNotFound) {
			return s.checkStored(ctx, f, next, err)
		}
		s.log.Error("could not store fetched entries", "feed", f.ID, "err", err)
		return s.recordFailure(ctx, f, manual, started, fetchedAt, base, fmt.Errorf("%w: %w", errSaveEntries, err))
	}
	s.logPolled(f, res.StatusCode, inserted, took, scheduled)
	if queueTranscripts && inserted > 0 {
		s.signalTranscripts()
	}
	if doc.IconURL == "" {
		s.backfillAvatar(ctx, f)
	}
	return time.Time{}
}

// storeOutcome stores the outcome of a successful poll of f with record,
// passing it the next fetch to store, scheduled: the next fetch of the poll
// (see nextPoll, with regular, the one its interval and the server's hints
// give), or an earlier fetch requested meanwhile (see keepRequested). The
// write happens only while f is still subscribed (see writeFeed), and is
// followed by recheckIngest, which returns scheduled as it then stands. next
// is returned also when nothing was stored: it is how long the feed must
// then be held (see checkStored).
func (s *Scheduler) storeOutcome(ctx context.Context, f store.Feed, started, regular time.Time,
	record func(scheduled time.Time) error) (next, scheduled time.Time, err error) {
	nextFor := func(cur store.Feed) time.Time { return s.nextPoll(ctx, cur, started, regular) }
	err = s.writeFeed(ctx, f, func(cur store.Feed) error {
		next = nextFor(cur)
		scheduled = keepRequested(f, cur, next)
		if err := record(scheduled); err != nil {
			return err
		}
		if at := s.recheckIngest(ctx, f.ID, nextFor); !at.IsZero() {
			scheduled = at
		}
		return nil
	})
	if next.IsZero() { // the feed's row could not be read
		next = s.nextPoll(ctx, f, started, regular)
	}
	return next, scheduled, err
}

// nextPoll returns the next fetch after a poll of cur that was sent at
// started: regular, or the feed's next digest ingestion time
// (ingestAfterPoll) when that comes first.
func (s *Scheduler) nextPoll(ctx context.Context, cur store.Feed, started, regular time.Time) time.Time {
	return earliest(regular, s.ingestAfterPoll(ctx, cur, started))
}

// ingestAfterPoll returns the next digest ingestion time of the feed after
// a poll of it that was sent at started, or the zero time for none.
//
// cur must be the feed's row read when the outcome is stored (in writeFeed),
// not as the fetch started: a feed moved to another folder meanwhile is
// fetched at the digest times of its new folder, which ScheduleIngest cannot
// set for a feed that is due (it only ever moves a fetch earlier). The
// outcome is stored in a transaction of its own, after that read, so a move
// or a digest change committed in between is caught by recheckIngest once
// it is stored. The ingestion time is the first after the request was sent,
// not after its answer: a request that straddles a digest time may have
// missed what was published for it, so the feed is due again at once, and
// the poll after that, sent after the digest time, schedules the next day's.
func (s *Scheduler) ingestAfterPoll(ctx context.Context, cur store.Feed, started time.Time) time.Time {
	return s.pollIngest(ctx, cur.ID, cur.FolderID, started)
}

// logPolled logs the one info line of a poll whose outcome was stored: the
// feed's URL (the new one after a followed permanent redirect) with its
// password redacted, the response status, the number of new entries, how
// long the fetch took and the next fetch as stored (scheduled). Nothing the
// feed controls, such as its title, is logged.
func (s *Scheduler) logPolled(f store.Feed, status, inserted int, took time.Duration, scheduled time.Time) {
	s.log.Info("polled feed", "feed", f.ID, "url", redact(f.URL), "status", status, "new", inserted,
		"took", took, "next_fetch", scheduled)
}

// recordFailure stores a failed poll: error_count + 1, last_error, and the
// next poll after failureDelay (a quick first retry, then backoff, both
// honouring Retry-After; capped at one interval for the failures
// cappedFailure names), or at the feed's next digest ingestion time when
// that comes first (see ingestAfterPoll, and recheckIngest after the
// write). The server's Retry-After stays a lower bound even then (see
// retryFloor). The request was sent at started and answered (or failed) at
// fetchedAt.
//
// A manual fetch (manual not nil, see manual.go) that fails does not count:
// error_count stays as it is while last_error and the last fetch time are
// stored (the refresh check in the UI waits for the latter). Its next poll
// is the one a failure at the current count would get (at least the first
// failure's), but never later than the feed's next fetch before the click,
// so refreshing a failing feed cannot push it further away; Retry-After
// still wins over both.
//
// A failure that cannot be stored leaves error_count where it was, so the
// next poll would look like this same failure again (a first one gets the
// quick retry) for as long as the database stays unwritable. The feed is
// then held as long as one more failure in a row would delay it.
func (s *Scheduler) recordFailure(ctx context.Context, f store.Feed, manual *manualRefresh, started, fetchedAt time.Time,
	base time.Duration, cause error) time.Time {
	s.noteFailure(f, cause)
	errorCount := f.ErrorCount + 1
	if manual != nil {
		errorCount = max(f.ErrorCount, 1) // the delay of a failure at the current count
	}
	ra := retryAfter(cause)
	capped := cappedFailure(f, cause)
	msg := lastErrorMessage(cause)
	// schedule returns the next poll and the hold for the feed's row cur.
	schedule := func(cur store.Feed) (next, hold time.Time) {
		ingest := s.ingestAfterPoll(ctx, cur, started)
		after := func(failures int) time.Time {
			at := earliest(fetchedAt.Add(failureDelay(base, failures, ra, capped)), ingest)
			return retryFloor(manualNext(manual, at, fetchedAt), fetchedAt, ra)
		}
		return after(errorCount), after(errorCount + 1)
	}
	record := s.st.RecordFetchError
	if manual != nil {
		record = s.st.RecordFetchErrorKeepCount
	}
	var hold time.Time
	warned := false
	warn := func(next time.Time) {
		warned = true
		s.log.Warn("feed fetch failed", "feed", f.ID, "url", redact(f.URL), "err", failureMessage(cause), "took", fetchedAt.Sub(started),
			"manual", manual != nil, "consecutive_failures", f.ErrorCount+boolInt(manual == nil), "next_fetch", next)
	}
	err := s.writeFeed(ctx, f, func(cur store.Feed) error {
		var next time.Time
		next, hold = schedule(cur)
		warn(next)
		if err := record(ctx, f.ID, msg, fetchedAt, keepRequested(f, cur, next)); err != nil {
			return err
		}
		s.recheckIngest(ctx, f.ID, func(cur store.Feed) time.Time {
			n, _ := schedule(cur)
			return n
		})
		return nil
	})
	if !warned { // the feed's row could not be read: the warning is logged all the same
		var next time.Time
		next, hold = schedule(f)
		warn(next)
	}
	return s.checkStored(ctx, f, hold, err)
}

// boolInt is 1 for true and 0 for false.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// writeFeed runs record, a store call that writes the outcome of polling f,
// only if f is still subscribed, passing it the feed's current row.
// Otherwise it returns an error wrapping store.ErrNotFound, also when a
// subscription created since f was read has been given f's id: the row is f
// only if its owner, created_at and URL are f's (created_at alone has
// one-second precision). Ids are never reused since migration 0008, so this
// is a second line of defence against writing one user's poll into another
// user's feed. The check and the write happen under idGuard, so no feed can
// be created in between.
func (s *Scheduler) writeFeed(ctx context.Context, f store.Feed, record func(cur store.Feed) error) error {
	s.idGuard.RLock()
	defer s.idGuard.RUnlock()
	cur, err := s.st.FeedByID(ctx, f.ID)
	if err != nil {
		return err
	}
	if cur.UserID != f.UserID || !cur.CreatedAt.Equal(f.CreatedAt) || cur.URL != f.URL {
		return fmt.Errorf("feed %d was replaced by a new subscription: %w", f.ID, store.ErrNotFound)
	}
	return record(cur)
}

// keepRequested returns next, the schedule a poll of f computed, unless the
// feed's stored next fetch (cur) was moved earlier while f was being
// fetched: a Refresh, or a shorter interval, asked for a fetch after this one
// had started. Overwriting that would silently drop the request, so the
// earlier time is kept and the feed is fetched again once this poll is done.
// Stored times have one-second precision, so a refresh made within the
// second of the one that started this fetch is absorbed by it.
func keepRequested(f, cur store.Feed, next time.Time) time.Time {
	if !cur.NextFetchAt.Equal(f.NextFetchAt) && cur.NextFetchAt.Before(next) {
		return cur.NextFetchAt
	}
	return next
}

// checkStored interprets the error of the store call that recorded a poll's
// outcome, returning hold, the time the feed must be held until, when the
// new schedule was not saved.
func (s *Scheduler) checkStored(ctx context.Context, f store.Feed, hold time.Time, err error) time.Time {
	switch {
	case err == nil, ctx.Err() != nil:
		return time.Time{}
	case errors.Is(err, store.ErrNotFound):
		s.log.Debug("feed removed while it was being fetched", "feed", f.ID)
		return time.Time{}
	}
	s.log.Error("could not store fetch outcome", "feed", f.ID, "err", err, "hold_until", hold)
	return hold
}

// followPermanentRedirect stores the feed's new URL after a 301/308 and
// returns the URL the feed now has. When another subscription already uses
// that URL the old one is kept, so the two feeds and their entries stay
// separate.
func (s *Scheduler) followPermanentRedirect(ctx context.Context, f store.Feed, newURL string) string {
	err := s.writeFeed(ctx, f, func(store.Feed) error { return s.st.UpdateFeedURL(ctx, f.ID, newURL) })
	switch {
	case err == nil:
		s.log.Info("feed moved permanently", "feed", f.ID, "from", redact(f.URL), "to", redact(newURL))
		return newURL
	case errors.Is(err, store.ErrConflict):
		s.log.Warn("feed moved to a URL that is already subscribed; keeping the old URL",
			"feed", f.ID, "url", redact(f.URL), "moved_to", redact(newURL))
	case ctx.Err() == nil && !errors.Is(err, store.ErrNotFound):
		s.log.Error("could not store the feed's new URL", "feed", f.ID, "moved_to", redact(newURL), "err", err)
	}
	return f.URL
}

// retryAfter extracts the server's Retry-After from a fetch error.
func retryAfter(err error) time.Duration {
	var se *fetch.StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// retryFloor keeps next no earlier than the server's Retry-After ra after
// fetchedAt, capped at config.MaxBackoff as in failureDelay, so that a
// digest's ingestion time never shortens the wait a server asked for.
func retryFloor(next, fetchedAt time.Time, ra time.Duration) time.Time {
	if ra <= 0 {
		return next
	}
	if floor := fetchedAt.Add(min(ra, config.MaxBackoff)); next.Before(floor) {
		return floor
	}
	return next
}

// errSaveEntries marks a failure to store a fetched document.
var errSaveEntries = errors.New("could not save entries")

// errParseFeed marks a fetched document that could not be parsed.
var errParseFeed = errors.New("could not parse the feed")

// The stored last errors: plain sentences that name no address, resolver,
// path or other internal detail.
const (
	msgNotAFeed   = "The address does not serve an RSS, Atom or JSON feed."
	msgMalformed  = "The feed is malformed and could not be read."
	msgTooComplex = "The feed is too deeply nested or has too many elements."
	msgNoResponse = "The site sent no response."
	msgGeneric    = "The feed could not be fetched."
)

// lastErrorMessage is the short, plain text stored as a feed's last error
// and shown to its owner. It maps each known kind of failure to a sentence
// and everything else to msgGeneric, never passing an error's own text
// through: that can carry a dialled or resolver address. HTTP statuses keep
// their wording (the 429 backoff reads it back, see stored429). The full
// error goes only to the log.
func lastErrorMessage(err error) string {
	var se *fetch.StatusError
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.As(err, &se):
		return failureMessage(se)
	case errors.Is(err, fetch.ErrPrivateAddress):
		return "The address is on a private network, and this server does not fetch those."
	case errors.Is(err, fetch.ErrTooLarge):
		return "The feed is larger than the size limit."
	case errors.Is(err, fetch.ErrRedirects):
		return "Too many redirects, or a redirect loop."
	case errors.Is(err, fetch.ErrScheme):
		return "Redirected to a URL that is not http or https."
	case errors.Is(err, context.DeadlineExceeded):
		return "The site took too long to respond."
	case errors.Is(err, errSaveEntries):
		return "The new entries could not be saved."
	case errors.Is(err, parse.ErrNotAFeed):
		return msgNotAFeed
	case errors.Is(err, parse.ErrFeedTooComplex):
		return msgTooComplex
	case errors.Is(err, errParseFeed):
		return msgMalformed
	case errors.Is(err, errNoResult):
		return msgNoResponse
	case errors.As(err, &dnsErr):
		return "Could not find the site's host name."
	case errors.As(err, &netErr):
		return "Could not connect to the site."
	}
	return msgGeneric
}

// failureMessage turns a poll error into the short, single-line last_error
// shown in the feed status view.
func failureMessage(err error) string {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if utf8.RuneCountInString(msg) <= maxErrorRunes {
		return msg
	}
	r := []rune(msg)
	return strings.TrimSpace(string(r[:maxErrorRunes-1])) + "…"
}

// newEntries converts parsed entries for the store, applying the fallback
// for a missing published date: updated, else fetchedAt.
func newEntries(list []parse.Entry, fetchedAt time.Time) []store.NewEntry {
	out := make([]store.NewEntry, 0, len(list))
	for _, e := range list {
		if e.GUID == "" {
			continue // parse always derives one; the store would reject the batch
		}
		published := e.PublishedAt
		if published.IsZero() {
			published = e.UpdatedAt
		}
		if published.IsZero() {
			published = fetchedAt
		}
		out = append(out, store.NewEntry{
			GUID:         e.GUID,
			URL:          e.URL,
			Title:        e.Title,
			SummaryHTML:  e.SummaryHTML,
			Author:       e.Author,
			ThumbnailURL: e.ThumbnailURL,
			PublishedAt:  published,
			UpdatedAt:    e.UpdatedAt,
		})
	}
	return out
}

// redact hides the credentials of a URL (its whole userinfo) for logs and
// error messages; see safeurl.
func redact(raw string) string {
	return safeurl.String(raw)
}
