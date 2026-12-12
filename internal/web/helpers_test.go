package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giacomomicoli/feedreader/internal/auth"
	"github.com/giacomomicoli/feedreader/internal/config"
	"github.com/giacomomicoli/feedreader/internal/fetch"
	"github.com/giacomomicoli/feedreader/internal/resolve"
	"github.com/giacomomicoli/feedreader/internal/sched"
	"github.com/giacomomicoli/feedreader/internal/store"
)

// fakeSched records refreshes and implements Preview/Subscribe against the
// real store, so subscribed feeds show up in the UI exactly as in production.
// The transcript switches and requests go to a real scheduler over the same
// store (never run, so it makes no request): the rules are production's.
type fakeSched struct {
	st store.Store
	*sched.Scheduler

	mu           sync.Mutex
	refreshed    []int64
	refreshAll   int
	previews     map[string]*sched.Preview
	previewErr   map[string]error
	previewCalls []string
	entries      map[string][]store.NewEntry
	subscribeErr error
	subs         []sched.Subscription
	// onSubscribe runs inside Subscribe before it returns, standing in for
	// whatever other requests do while the feed is being fetched.
	onSubscribe func(sched.Subscription)

	rescheduled   []int64
	rescheduleSec []int // the feed's stored interval when Reschedule ran
	rescheduleErr error

	ingested  [][]int64 // the feed ids of each ScheduleIngest call
	ingestErr error

	modes      []modeCall // SetMode calls
	setModeErr error
}

// modeCall is one SetMode call.
type modeCall struct {
	id   int64
	mode resolve.Mode
}

// SetMode switches the feed's URL in the real store as the scheduler does
// (see sched.Scheduler.SetMode), unless setModeErr is set.
func (f *fakeSched) SetMode(ctx context.Context, uid, id int64, m resolve.Mode) (store.Feed, error) {
	us := f.st.ForUser(uid)
	f.mu.Lock()
	f.modes = append(f.modes, modeCall{id, m})
	err := f.setModeErr
	f.mu.Unlock()
	if err != nil {
		return store.Feed{}, err
	}
	if _, ok := resolve.ParseMode(string(m)); !ok {
		return store.Feed{}, fmt.Errorf("fake set mode: %w", store.ErrInvalid)
	}
	fd, err := us.GetFeed(ctx, id)
	if err != nil {
		return store.Feed{}, err
	}
	ch, cur, ok := resolve.FeedMode(fd.URL)
	if !ok || fd.Kind != store.KindYouTube {
		return store.Feed{}, fmt.Errorf("fake set mode: %w", store.ErrInvalid)
	}
	if cur == m {
		return fd, nil
	}
	if err := us.ChangeFeedURL(ctx, id, fd.URL, resolve.ModeFeedURL(ch, m), time.Now(), false); err != nil {
		return store.Feed{}, err
	}
	return us.GetFeed(ctx, id)
}

func (f *fakeSched) ScheduleIngest(_ context.Context, _ int64, feedIDs []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ingested = append(f.ingested, slices.Clone(feedIDs))
	return f.ingestErr
}

func (f *fakeSched) Reschedule(ctx context.Context, uid, id int64) error {
	fd, err := f.st.ForUser(uid).GetFeed(ctx, id)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rescheduled = append(f.rescheduled, id)
	f.rescheduleSec = append(f.rescheduleSec, fd.IntervalSec)
	return f.rescheduleErr
}

func (f *fakeSched) Refresh(_ context.Context, _, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshed = append(f.refreshed, id)
	return nil
}

func (f *fakeSched) RefreshAll(context.Context, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshAll++
	return nil
}

func (f *fakeSched) Preview(_ context.Context, _ int64, feedURL string) (*sched.Preview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewCalls = append(f.previewCalls, feedURL)
	if err := f.previewErr[feedURL]; err != nil {
		return nil, err
	}
	p, ok := f.previews[feedURL]
	if !ok {
		return nil, fmt.Errorf("fake preview: %w", resolve.ErrNoFeed)
	}
	return p, nil
}

func (f *fakeSched) Subscribe(ctx context.Context, uid int64, sub sched.Subscription) (store.Feed, error) {
	f.mu.Lock()
	f.subs = append(f.subs, sub)
	err := f.subscribeErr
	p := f.previews[sub.FeedURL]
	entries := f.entries[sub.FeedURL]
	hook := f.onSubscribe
	f.mu.Unlock()
	if hook != nil {
		hook(sub)
	}
	if err != nil {
		return store.Feed{}, err
	}
	kind, title := store.KindRSS, ""
	if p != nil {
		kind, title = p.Kind, p.Title
	}
	now := time.Now()
	return f.st.ForUser(uid).CreateFeed(ctx, store.NewFeed{
		Kind: kind, URL: sub.FeedURL, Title: sub.Title, OriginalTitle: title,
		FolderID: sub.FolderID, FetchedAt: now.Add(-time.Minute), NextFetchAt: now.Add(time.Hour),
	}, entries, config.InitialUnread)
}

// fakeResolver answers from fixed tables.
type fakeResolver struct {
	mu      sync.Mutex
	results map[string]*resolve.Result
	errs    map[string]error
	calls   []string
}

func (f *fakeResolver) Resolve(_ context.Context, raw string) (*resolve.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, raw)
	if err := f.errs[raw]; err != nil {
		return nil, err
	}
	if r, ok := f.results[raw]; ok {
		return r, nil
	}
	return nil, resolve.ErrNoFeed
}

// user1Store is the system store plus user 1's view of it, for seeding
// and checking user 1's data in tests.
type user1Store struct {
	*store.SQLite
	store.UserStore
}

// testEnv is a server backed by a real SQLite store in a temp dir.
type testEnv struct {
	t      *testing.T
	owner  store.User
	cookie *http.Cookie // user 1's session
	st     user1Store
	sched  *fakeSched
	res    *fakeResolver
	srv    *server
	h      http.Handler
	delays *delays // the sign-in throttle's delays, recorded instead of slept
}

// delays records the sign-in throttle's delays without sleeping.
type delays struct {
	mu sync.Mutex
	d  []time.Duration
}

func (d *delays) sleep(_ context.Context, dur time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.d = append(d.d, dur)
	return nil
}

func (d *delays) last() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.d) == 0 {
		return 0
	}
	return d.d[len(d.d)-1]
}

func (d *delays) all() []time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Duration(nil), d.d...)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := user1Store{SQLite: db, UserStore: db.ForUser(1)}
	cfg := config.Default()
	fs := &fakeSched{st: st, previews: map[string]*sched.Preview{}, previewErr: map[string]error{},
		entries: map[string][]store.NewEntry{}, Scheduler: sched.New(st, nil, cfg, nil)}
	fr := &fakeResolver{results: map[string]*resolve.Result{}, errs: map[string]error{}}
	srv, err := newServer(Deps{Config: cfg, Store: st, Sched: fs, Resolver: fr})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.hasher = auth.NewHasher(testHashParams, 2, time.Second)
	rec := &delays{}
	srv.throttle = newLoginThrottle(rec.sleep)
	e := &testEnv{t: t, st: st, sched: fs, res: fr, srv: srv, h: srv.handler(), delays: rec}
	e.owner = e.addAccount(1, testUsername, testPassword)
	e.cookie = e.sessionCookie(e.owner.ID)
	return e
}

// testHashParams keeps password hashing fast in tests; the production
// costs are checked in internal/config.
var testHashParams = auth.Params{Time: 1, MemoryKiB: 64, Threads: 1}

const (
	testUsername = "owner"
	testPassword = "correct horse battery"
)

// addAccount claims user 1 (id 1) or adds another user, with password.
func (e *testEnv) addAccount(id int64, username, password string) store.User {
	e.t.Helper()
	ctx := context.Background()
	h, err := e.srv.hasher.Hash(ctx, password)
	if err != nil {
		e.t.Fatal(err)
	}
	if id == 1 {
		u, err := e.st.ClaimFirstUser(ctx, username, h)
		if err != nil {
			e.t.Fatalf("claim: %v", err)
		}
		return u
	}
	_, digest, _ := auth.NewToken()
	now := time.Now()
	if _, err := e.st.CreateInvite(ctx, digest, 1, now, now.Add(time.Hour), 100); err != nil {
		e.t.Fatalf("invite: %v", err)
	}
	u, err := e.st.RedeemInvite(ctx, digest, username, h, now, 100)
	if err != nil {
		e.t.Fatalf("redeem: %v", err)
	}
	return u
}

// sessionCookie signs userID in and returns the session cookie.
func (e *testEnv) sessionCookie(userID int64) *http.Cookie {
	e.t.Helper()
	tok, digest, _ := auth.NewToken()
	now := time.Now()
	if err := e.st.CreateSession(context.Background(), digest, userID, now, now.Add(time.Hour), 100); err != nil {
		e.t.Fatalf("session: %v", err)
	}
	return &http.Cookie{Name: sessionCookiePlain, Value: tok}
}

// asUser makes a request as the user of cookie c instead of the owner.
func asUser(c *http.Cookie) reqOpt {
	return func(r *http.Request) {
		r.Header.Del("Cookie")
		r.AddCookie(c)
	}
}

// anonymous makes a request without a session.
func anonymous(r *http.Request) { r.Header.Del("Cookie") }

// makeEntries builds n entries, the newest last, published hourly up to
// two hours ago.
func makeEntries(prefix string, n int) []store.NewEntry {
	out := make([]store.NewEntry, n)
	base := time.Now().Add(-time.Duration(n+2) * time.Hour)
	for i := range out {
		out[i] = store.NewEntry{
			GUID:        fmt.Sprintf("%s-%d", prefix, i),
			URL:         fmt.Sprintf("https://example.com/%s/%d", prefix, i),
			Title:       fmt.Sprintf("%s entry %d", prefix, i),
			SummaryHTML: fmt.Sprintf("<p>Summary of %s entry %d</p>", prefix, i),
			PublishedAt: base.Add(time.Duration(i) * time.Hour),
		}
	}
	return out
}

// addFeed subscribes a feed directly through the store.
func (e *testEnv) addFeed(kind store.Kind, slug, title string, folderID int64, entries []store.NewEntry) store.Feed {
	e.t.Helper()
	now := time.Now()
	f, err := e.st.CreateFeed(context.Background(), store.NewFeed{
		Kind: kind, URL: "https://example.com/" + slug + "/feed.xml", Title: title, OriginalTitle: title,
		FolderID: folderID, FetchedAt: now.Add(-time.Hour), NextFetchAt: now.Add(time.Hour),
	}, entries, config.InitialUnread)
	if err != nil {
		e.t.Fatalf("create feed %s: %v", slug, err)
	}
	return f
}

func (e *testEnv) addFolder(name string) store.Folder {
	e.t.Helper()
	f, err := e.st.CreateFolder(context.Background(), name)
	if err != nil {
		e.t.Fatalf("create folder %s: %v", name, err)
	}
	return f
}

// entries returns all entries of a feed, newest first.
func (e *testEnv) entries(feedID int64) []store.EntryView {
	e.t.Helper()
	p, err := e.st.ListEntries(context.Background(), store.ListQuery{
		Scope: store.Scope{Kind: store.ScopeFeed, ID: feedID}, Limit: 1000})
	if err != nil {
		e.t.Fatalf("list entries: %v", err)
	}
	return p.Entries
}

func (e *testEnv) entry(id int64) store.EntryView {
	e.t.Helper()
	v, err := e.st.GetEntry(context.Background(), id)
	if err != nil {
		e.t.Fatalf("get entry %d: %v", id, err)
	}
	return v
}

type reqOpt func(*http.Request)

func htmx(r *http.Request) { r.Header.Set("HX-Request", "true") }

func withHeader(k, v string) reqOpt { return func(r *http.Request) { r.Header.Set(k, v) } }

// testHost is the Host test requests carry unless withHost says otherwise:
// the default listen address, as a browser on the same machine sends it.
const testHost = "localhost:8080"

func withHost(h string) reqOpt { return func(r *http.Request) { r.Host = h } }

// captureLogs sends the server's log output, debug level included, to the
// returned buffer from now on.
func (e *testEnv) captureLogs() *bytes.Buffer {
	var buf bytes.Buffer
	e.srv.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &buf
}

// do performs a request against the full handler (middleware included).
func (e *testEnv) do(method, target string, form url.Values, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, target, body)
	r.Host = testHost
	r.AddCookie(e.cookie)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *testEnv) get(target string, opts ...reqOpt) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, target, nil, opts...)
}

func (e *testEnv) post(target string, form url.Values, opts ...reqOpt) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	return e.do(http.MethodPost, target, form, opts...)
}

func wantStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d; body:\n%s", w.Code, status, w.Body.String())
	}
}

func wantContains(t *testing.T, body string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(body, s) {
			t.Errorf("body does not contain %q\nbody:\n%s", s, body)
		}
	}
}

func wantNotContains(t *testing.T, body string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if strings.Contains(body, s) {
			t.Errorf("body unexpectedly contains %q", s)
		}
	}
}

var oobBadgeRE = regexp.MustCompile(`<span class="badge" id="([a-z0-9-]+)" hx-swap-oob="true">(\d*)</span>`)

// oobBadges extracts out-of-band badge values ("" = zero) by element id.
func oobBadges(body string) map[string]string {
	out := map[string]string{}
	for _, m := range oobBadgeRE.FindAllStringSubmatch(body, -1) {
		out[m[1]] = m[2]
	}
	return out
}

var cardRE = regexp.MustCompile(`<article class="card[^"]*" id="entry-(\d+)"`)

// cardIDs lists the entry ids of the cards in a body, in order.
func cardIDs(body string) []string {
	var ids []string
	for _, m := range cardRE.FindAllStringSubmatch(body, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

var hxGetMoreRE = regexp.MustCompile(`hx-get="(/entries\?[^"]+)"`)

// loadMoreURL returns the htmx URL of the "Load more" button, or "".
func loadMoreURL(body string) string {
	m := hxGetMoreRE.FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return strings.ReplaceAll(m[1], "&amp;", "&")
}

func idStr(id int64) string { return fmt.Sprint(id) }

// dump renders every user-data row, to show that a request changed
// nothing.
func (s user1Store) dump(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	ctx := context.Background()
	for _, uid := range []int64{1, 2} {
		us := s.ForUser(uid)
		folders, err := us.ListFolders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		feeds, err := us.ListFeeds(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tags, err := us.ListTags(ctx)
		if err != nil {
			t.Fatal(err)
		}
		page, err := us.ListEntries(ctx, store.ListQuery{Scope: store.Scope{Kind: store.ScopeAll}, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sb, "user %d: %+v\n%+v\n%+v\n%+v\n", uid, folders, feeds, tags, page.Entries)
	}
	return sb.String()
}

func fetchPrivateErr() error { return fetch.ErrPrivateAddress }
