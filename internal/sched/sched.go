// Package sched runs the polling scheduler: a dispatcher that
// watches next_fetch_at, a bounded worker pool (at most cfg.FetchWorkers
// concurrent polls, at most one in flight per feed), startup staggering,
// failure backoff, and the add-feed pipeline (preview + subscribe).
//
// The add flow's fetch happens immediately, so it does not queue
// behind the polling pool: it has its own addFetchSlots, and the scheduler
// never runs more than cfg.FetchWorkers + addFetchSlots fetches at once.
// With video transcripts on (cfg.Transcripts), RunTranscripts adds at most
// one more: cfg.FetchWorkers + addFetchSlots + 1.
package sched

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/fetch"
	"github.com/giacomomicoli/feedreader/internal/store"
)

// Fetcher is the subset of *fetch.Client the scheduler needs.
type Fetcher interface {
	Fetch(ctx context.Context, r fetch.Request) (*fetch.Result, error)
}

// Preview is what the add-feed confirmation form shows after the immediate
// first fetch.
type Preview struct {
	FeedURL    string // final feed URL (after permanent redirects)
	Kind       store.Kind
	Title      string // feed title, used to pre-fill the editable title
	SiteURL    string
	EntryCount int
	// Pending is set when the feed did not answer but may be subscribed to
	// anyway (see Scheduler.Preview); FeedURL is then the channel's
	// canonical feed URL, Title and IconURL its name and avatar from its
	// page on YouTube (either may be ""), and EntryCount 0.
	Pending bool
	IconURL string
	// Fallback is set when the feed did not answer and its entries are
	// the channel's videos as YouTube's web API lists them (see
	// addFallback); Subscribe then stores those.
	Fallback bool
}

// Subscription is the confirmed add-feed form.
type Subscription struct {
	FeedURL  string
	Title    string // user-edited; "" = use the feed's own title
	FolderID int64  // 0 = uncategorized
	// IconURL is the icon the resolver found for the feed (a YouTube channel's
	// avatar), stored when the feed has none of its own and it is an http(s)
	// URL; "" = none.
	IconURL string
	// AllowPending is the user's consent to subscribe while the feed is not
	// answering, given on a pending Preview. It is consent only: Subscribe
	// checks for itself that a pending subscription is warranted (see
	// subscribePending).
	AllowPending bool
}

// addFetchSlots bounds the add flow's concurrent fetches (Preview, and
// Subscribe without a cached preview). It is an implementation detail, not a
// documented default: one user adds feeds one at a time, so two slots leave
// room for a second tab without letting the add form multiply outbound
// requests.
const addFetchSlots = 2

// errAlreadyRunning is returned by a Run call that overlaps another one.
var errAlreadyRunning = errors.New("sched: Run is already running")

// Scheduler polls feeds and implements the add-feed pipeline.
//
// One dispatcher goroutine (Run) reads the schedule from the store and hands
// due feeds to at most cfg.FetchWorkers concurrent fetches, never two of the
// same feed at once. It sleeps until the earliest of: the next next_fetch_at,
// a wake-up from Refresh, RefreshAll or Subscribe, or a fetch finishing. With
// no feeds it waits for a wake-up only, so nothing is ever fetched before the
// first subscription.
//
// The methods are safe for concurrent use. Preview and Subscribe work
// whether or not Run is active.
type Scheduler struct {
	st      store.Store
	fetcher Fetcher
	cfg     config.Config
	log     *slog.Logger
	now     func() time.Time // clock; replaced in tests
	// loc is the time zone of digest ingestion times: the server's local
	// time zone; replaced in tests.
	loc *time.Location

	wake    chan struct{} // capacity 1: pending wake-ups coalesce
	running atomic.Bool
	cache   *previewCache
	// channels holds the YouTube channels whose pages confirmed them for a
	// pending subscription (see pending.go).
	channels *channelCache

	// addSlots is a semaphore of addFetchSlots for the add flow's fetches.
	addSlots chan struct{}

	// idGuard stops a poll from writing into a subscription created while
	// its feed was being fetched, possibly another user's. Feed ids are
	// never reused since migration 0008, so this is a second line of
	// defence: poll writes hold the read lock while they check that the row
	// is still the feed that was fetched (same URL and owner) and write it;
	// Subscribe, the only code that creates feeds, does so under the write
	// lock, so no row can change identity between that check and the write.
	idGuard sync.RWMutex

	// unhold carries Refresh and RefreshAll requests to the dispatcher, which
	// then lifts the matching holds (see outcome.holdUntil).
	unholdMu sync.Mutex
	unhold   map[int64]struct{}

	// manual holds the feeds whose next fetch a Refresh or RefreshAll click
	// asked for (see manual.go).
	manualMu  sync.Mutex
	manual    map[int64]manualRefresh
	manualGen uint64 // last manualRefresh.gen handed out

	// avatarTried holds the channel feed URLs whose page a poll has fetched
	// for an avatar in this run (see backfillAvatar).
	avatarMu    sync.Mutex
	avatarTried map[string]struct{}

	// Video transcripts (see RunTranscripts). transcriptWake (capacity 1)
	// tells the worker that a poll queued videos. The pauses, the sleep and
	// the timer the worker waits on until a queued video falls due are
	// fields so that tests can replace them.
	transcribing           atomic.Bool
	transcriptWake         chan struct{}
	transcriptDelay        time.Duration
	transcriptBlockedPause time.Duration
	sleep                  func(ctx context.Context, d time.Duration)
	transcriptTimer        func(d time.Duration) (c <-chan time.Time, stop func() bool)
	// rateLimited holds the feeds whose last failed poll was a server's
	// rate limit (see mode.go).
	rateMu      sync.Mutex
	rateLimited map[int64]rateLimitMark

	// The YouTube fallback's pacing (see fallbackTurn): the earliest time
	// of its next request, the least time between two, and the sleep;
	// tests replace the last two.
	fallbackMu      sync.Mutex
	fallbackNext    time.Time
	fallbackSpacing time.Duration
	fallbackSleep   func(ctx context.Context, d time.Duration)
}

// New creates a scheduler. It makes no HTTP request until Run is called and
// at least one feed exists.
//
// A non-positive cfg.FetchWorkers, cfg.PollInterval or
// cfg.PollIntervalYouTube falls back to config.DefaultFetchWorkers,
// config.DefaultPollInterval or config.DefaultYouTubePollInterval; a nil log
// discards output.
func New(st store.Store, f Fetcher, cfg config.Config, log *slog.Logger) *Scheduler {
	if cfg.FetchWorkers < 1 {
		cfg.FetchWorkers = config.DefaultFetchWorkers
	}
	cfg.PollInterval = DefaultInterval(cfg, store.KindRSS)
	cfg.PollIntervalYouTube = DefaultInterval(cfg, store.KindYouTube)
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Scheduler{
		st:          st,
		fetcher:     f,
		cfg:         cfg,
		log:         log,
		now:         time.Now,
		loc:         time.Local,
		wake:        make(chan struct{}, 1),
		cache:       newPreviewCache(previewCacheTTL, previewCacheMax),
		channels:    newChannelCache(),
		addSlots:    make(chan struct{}, addFetchSlots),
		unhold:      make(map[int64]struct{}),
		manual:      make(map[int64]manualRefresh),
		avatarTried: make(map[string]struct{}),

		transcriptWake:         make(chan struct{}, 1),
		transcriptDelay:        config.TranscriptDelay,
		transcriptBlockedPause: config.TranscriptBlockedPause,
		sleep:                  sleepCtx,
		transcriptTimer:        newTimer,
		rateLimited:            make(map[int64]rateLimitMark),
		fallbackSpacing:        config.YouTubeFallbackSpacing,
		fallbackSleep:          sleepCtx,
	}
}

// Run staggers overdue feeds, then dispatches due feeds until ctx is done.
// It returns after in-flight fetches have stopped.
//
// Fetches interrupted by ctx are not recorded as failures: such feeds stay
// due and are fetched again after the next start. Store errors are logged
// and retried, never returned. Run returns an error only when another Run
// call on the same scheduler is still active.
func (s *Scheduler) Run(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return errAlreadyRunning
	}
	defer s.running.Store(false)

	s.log.Info("scheduler started", "workers", s.cfg.FetchWorkers, "interval", s.cfg.PollInterval,
		"youtube_interval", s.cfg.PollIntervalYouTube)
	if err := s.stagger(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("could not stagger overdue feeds", "err", err)
	}
	newDispatcher(s).run(ctx)
	s.log.Info("scheduler stopped")
	return nil
}

// Refresh forces an immediate fetch of one feed. It returns an error
// wrapping store.ErrNotFound when the feed does not exist. A feed that is
// already being fetched is not fetched a second time concurrently: it is
// fetched again as soon as that fetch is done (see keepRequested), however
// many refreshes arrived meanwhile.
//
// The fetch is manual (see manual.go): if it fails, the failure is stored
// but not counted, and the feed's next fetch is never later than before the
// click.
//
// A feed held back because the outcome of its last poll could not be stored
// is released: the schedule write that Refresh just made shows the store is
// writable again.
func (s *Scheduler) Refresh(ctx context.Context, userID, feedID int64) error {
	f, err := s.st.ForUser(userID).GetFeed(ctx, feedID)
	if err != nil {
		return fmt.Errorf("sched: refresh feed %d: %w", feedID, err)
	}
	// Marked before the fetch is scheduled, so the dispatcher cannot start
	// it unmarked.
	undo := s.markManual(f)
	if err := s.st.SetNextFetch(ctx, feedID, s.now()); err != nil {
		undo()
		return fmt.Errorf("sched: refresh feed %d: %w", feedID, err)
	}
	s.unholdMu.Lock()
	s.unhold[feedID] = struct{}{}
	s.unholdMu.Unlock()
	s.signal()
	return nil
}

// RefreshAll forces an immediate fetch of every feed of the user, as
// manual fetches (see Refresh), releasing those of them that are held as
// Refresh does. Other users' feeds are left alone. The fetches still go
// through the worker pool, so at most cfg.FetchWorkers run at once.
func (s *Scheduler) RefreshAll(ctx context.Context, userID int64) error {
	us := s.st.ForUser(userID)
	feeds, err := us.ListFeeds(ctx)
	if err != nil {
		return fmt.Errorf("sched: refresh all feeds: %w", err)
	}
	undo := make([]func(), 0, len(feeds))
	for _, f := range feeds {
		undo = append(undo, s.markManual(f))
	}
	if err := us.ScheduleAllFeeds(ctx, s.now()); err != nil {
		for _, u := range undo {
			u()
		}
		return fmt.Errorf("sched: refresh all feeds: %w", err)
	}
	s.unholdMu.Lock()
	for _, f := range feeds {
		s.unhold[f.ID] = struct{}{}
	}
	s.unholdMu.Unlock()
	s.signal()
	return nil
}

// Reschedule applies a changed poll interval to feedID's next fetch now,
// instead of after the schedule made with the old interval fires (the
// per-feed override): the next fetch moves to the last fetch plus the new
// interval, raised by the feed's stored <ttl>, or to now when that time has
// passed, and to the feed's next digest ingestion time when that is earlier.
// It only ever moves a fetch earlier, leaves alone a feed that is in failure
// backoff (it may be waiting out a Retry-After, see recordFailure), and
// leaves the interval out for a feed that has never been fetched. It returns
// an error wrapping store.ErrNotFound when the feed does not exist.
func (s *Scheduler) Reschedule(ctx context.Context, userID, feedID int64) error {
	f, err := s.st.ForUser(userID).GetFeed(ctx, feedID)
	if err != nil {
		return fmt.Errorf("sched: reschedule feed %d: %w", feedID, err)
	}
	if inBackoff(f) {
		return nil
	}
	now := s.now()
	var next time.Time
	if !f.LastFetchedAt.IsZero() {
		next = f.LastFetchedAt.Add(withHints(s.baseInterval(f), storedTTL(f), 0))
		if next.Before(now) {
			next = now
		}
	}
	ingest, err := s.nextIngest(ctx, f.ID, f.FolderID, now)
	if err == nil {
		err = s.advance(ctx, f, earliest(next, ingest))
	}
	if err != nil {
		return fmt.Errorf("sched: reschedule feed %d: %w", feedID, err)
	}
	return nil
}

// takeUnholds returns and clears the feeds whose holds Refresh or
// RefreshAll asked to lift.
func (s *Scheduler) takeUnholds() map[int64]struct{} {
	s.unholdMu.Lock()
	defer s.unholdMu.Unlock()
	if len(s.unhold) == 0 {
		return nil
	}
	ids := s.unhold
	s.unhold = make(map[int64]struct{})
	return ids
}

// Preview fetches and parses feedURL once, immediately, and caches the
// result briefly for Subscribe. When the resolver (ResolveFetcher) or an
// earlier Preview fetched the feed less than previewCacheTTL ago, that fetch
// is used instead. The fetch does not wait
// for the polling pool; it waits only while addFetchSlots other add-flow
// fetches are running.
//
// Errors wrap the fetch and parse errors (*fetch.StatusError,
// fetch.ErrTooLarge, parse.ErrNotAFeed, …) so callers can tell the user what
// went wrong. An empty URL yields an error wrapping store.ErrInvalid.
//
// A YouTube channel feed (in any mode) whose endpoint answers 404 or 5xx
// (YouTube serves working channels' feeds with such errors for hours at a
// time) is read from YouTube's web API instead, with FR_YOUTUBE_FALLBACK
// on: the preview is then a Fallback one, titled with the channel's name,
// and Subscribe stores those videos (see addFallback). When that fails
// too, it is not an error either when YouTube's page of the channel,
// fetched once more, confirms the channel: the preview is then Pending,
// and Subscribe with AllowPending can store the channel before its feed
// answers (see subscribePending).
//
// The add flow's caches are kept per user: one user's fetches are never
// reused for another user.
func (s *Scheduler) Preview(ctx context.Context, userID int64, feedURL string) (*Preview, error) {
	ctx = WithUser(ctx, userID)
	feedURL = strings.TrimSpace(feedURL)
	if feedURL == "" {
		return nil, fmt.Errorf("sched: preview: empty feed URL: %w", store.ErrInvalid)
	}
	fd := s.cache.get(cacheKey(ctx, feedURL), s.now()) // fetched moments ago by the resolver
	if fd == nil {
		var err error
		if fd, err = s.fetchFeedOrFallback(ctx, feedURL); err != nil {
			if p := s.pendingPreview(ctx, feedURL, err); p != nil {
				return p, nil
			}
			return nil, fmt.Errorf("sched: preview: %w", err)
		}
	}
	return &Preview{
		FeedURL:    fd.feedURL,
		Kind:       fd.kind,
		Title:      fd.doc.Title,
		SiteURL:    fd.doc.SiteURL,
		EntryCount: len(fd.doc.Entries),
		Fallback:   fd.fallback,
	}, nil
}

// Subscribe stores the feed and all its entries (newest
// config.InitialUnread unread, rest read), reusing the cached Preview fetch
// when fresh, and schedules its next poll. Returns store.ErrConflict if
// already subscribed.
//
// The stored URL is the final feed URL (after permanent redirects). The
// title is sub.Title, else the feed's own title, else the URL's host. The
// icon is the feed's own, else sub.IconURL, else for a YouTube channel feed
// (in any mode, see SetMode) the avatar on the channel's page, looked up
// with one more request once the subscription is stored (see lookupAvatar). The first poll is
// scheduled one interval of the feed's kind (raised by the feed's <ttl> and
// Cache-Control max-age hints) after now, or at the first ingestion time of
// a digest that names the folder after the stored fetch was sent, when that
// comes first. That fetch may be a Preview's from up to previewCacheTTL ago:
// a digest time that has passed since then may be missing from it, so the
// feed is then due at once (one extra fetch, as after a poll that straddles
// a digest time). The folder's ingestion times are read again once the feed
// is created (see recheckIngest).
//
// A YouTube channel's feed that does not answer is read from YouTube's web
// API as in Preview (see addFallback). When that fails too, with
// sub.AllowPending, it may still be stored as a pending subscription; see
// subscribePending.
func (s *Scheduler) Subscribe(ctx context.Context, userID int64, sub Subscription) (store.Feed, error) {
	ctx = WithUser(ctx, userID)
	feedURL := strings.TrimSpace(sub.FeedURL)
	if feedURL == "" {
		return store.Feed{}, fmt.Errorf("sched: subscribe: empty feed URL: %w", store.ErrInvalid)
	}
	if err := s.ensureNotSubscribed(ctx, userID, feedURL); err != nil {
		return store.Feed{}, err
	}
	fd := s.cache.get(cacheKey(ctx, feedURL), s.now())
	if fd == nil {
		started := s.now()
		var err error
		if fd, err = s.fetchFeedOrFallback(ctx, feedURL); err != nil {
			if sub.AllowPending {
				if feed, ok, perr := s.subscribePending(ctx, userID, sub, feedURL, started, s.now(), err); ok {
					return feed, perr
				}
			}
			return store.Feed{}, fmt.Errorf("sched: subscribe: %w", err)
		}
	}

	regular := s.now().Add(withHints(s.baseInterval(store.Feed{Kind: fd.kind}), fd.doc.TTL, fd.maxAge))
	// next is the first poll of the new feed, for its row cur.
	next := func(cur store.Feed) time.Time {
		return earliest(regular, s.pollIngest(ctx, cur.ID, cur.FolderID, fd.started))
	}
	nf := store.NewFeed{
		Kind:          fd.kind,
		URL:           fd.feedURL,
		SiteURL:       fd.doc.SiteURL,
		Title:         subscriptionTitle(sub.Title, fd),
		OriginalTitle: fd.doc.Title,
		IconURL:       cmp.Or(fd.doc.IconURL, iconHint(sub.IconURL)),
		FolderID:      sub.FolderID,
		ETag:          fd.etag,
		LastModified:  fd.lastModified,
		FetchedAt:     fd.fetchedAt,
		NextFetchAt:   next(store.Feed{FolderID: sub.FolderID}),
		TTLSec:        ttlSec(fd.doc.TTL),
	}
	entries := newEntries(fd.doc.Entries, fd.fetchedAt)
	s.idGuard.Lock()
	feed, err := s.st.ForUser(userID).CreateFeed(ctx, nf, entries, config.InitialUnread)
	if err == nil {
		if at := s.recheckIngest(ctx, feed.ID, next); !at.IsZero() {
			feed.NextFetchAt = at
		}
	}
	s.idGuard.Unlock()
	if err != nil {
		return store.Feed{}, fmt.Errorf("sched: subscribe %s: %w", redact(fd.feedURL), err)
	}
	s.cache.drop(cacheKey(ctx, feedURL), cacheKey(ctx, fd.feedURL))
	if feed.IconURL == "" {
		// Best-effort, once the subscription is stored: a slow page, or a
		// request that ends meanwhile, cannot make it fail.
		if avatar := s.lookupAvatar(ctx, resolveFetcher{s}, feed.URL); avatar != "" && s.storeAvatar(ctx, feed, avatar) == nil {
			feed.IconURL = avatar
		}
	}
	s.log.Info("stored new subscription", "feed", feed.ID, "url", redact(feed.URL), "entries", len(entries),
		"next_fetch", feed.NextFetchAt)
	s.signal()
	return feed, nil
}

// ensureNotSubscribed returns an error wrapping store.ErrConflict when
// feedURL is already one of the user's subscriptions, without any network
// access.
func (s *Scheduler) ensureNotSubscribed(ctx context.Context, userID int64, feedURL string) error {
	f, err := s.st.ForUser(userID).GetFeedByURL(ctx, feedURL)
	switch {
	case err == nil:
		return fmt.Errorf("sched: subscribe %s: already subscribed as feed %d: %w",
			redact(feedURL), f.ID, store.ErrConflict)
	case errors.Is(err, store.ErrNotFound):
		return nil
	default:
		return fmt.Errorf("sched: subscribe %s: %w", redact(feedURL), err)
	}
}

// signal wakes the dispatcher without blocking; wake-ups that arrive while
// one is already pending coalesce.
func (s *Scheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
