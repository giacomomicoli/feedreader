package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/giacomomicoli/feedreader/internal/config"
)

// addTestUser inserts a claimed user with the given id directly, so these
// tests do not depend on the account methods.
func addTestUser(t *testing.T, s *testDB, id int64, name string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO users (id, username, username_key, password_hash, created_at)
		VALUES (?, ?, ?, 'not-a-real-hash', 0)`, id, name, foldName(name)); err != nil {
		t.Fatalf("add user %d: %v", id, err)
	}
}

// dumpDB renders every row of every user-data table, in a fixed order, so a
// test can tell that nothing at all changed.
func dumpDB(t *testing.T, s *testDB) string {
	t.Helper()
	var sb strings.Builder
	for _, q := range []string{
		`SELECT * FROM folders ORDER BY id`,
		`SELECT * FROM feeds ORDER BY id`,
		`SELECT * FROM entries ORDER BY id`,
		`SELECT * FROM tags ORDER BY id`,
		`SELECT * FROM entry_tags ORDER BY entry_id, tag_id`,
		`SELECT * FROM digests ORDER BY id`,
		`SELECT * FROM digest_feeds ORDER BY digest_id, feed_id`,
		`SELECT * FROM digest_folders ORDER BY digest_id, folder_id`,
		`SELECT * FROM digest_tags ORDER BY digest_id, tag_id`,
		`SELECT * FROM entry_transcripts ORDER BY entry_id`,
		`SELECT * FROM user_settings ORDER BY user_id, key`,
	} {
		rows, err := s.db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&sb, q, vals)
		}
		rows.Close()
	}
	return sb.String()
}

// isolationFixture is user 1's library (one of everything) and an empty
// user 2.
type isolationFixture struct {
	s                     *testDB
	u2                    UserStore
	folder                Folder
	feed                  Feed
	entry, taggedEntry    int64
	tag                   Tag
	digest                Digest
	transcriptEntry       int64
	u2Folder              Folder
	u2Feed                Feed
	u2Entry               int64
	u2Digest              Digest
	feedURL, u2OwnFeedURL string
}

func newIsolationFixture(t *testing.T) *isolationFixture {
	t.Helper()
	s := openTest(t)
	ctx := t.Context()
	addTestUser(t, s, 2, "bob")
	fx := &isolationFixture{s: s, u2: s.ForUser(2), feedURL: channelFeed, u2OwnFeedURL: "https://own.example/feed"}
	fx.folder = mustFolder(t, s, "Videos")
	nf := newFeed(channelFeed, KindYouTube)
	nf.FolderID = fx.folder.ID
	fx.feed = mustCreateFeed(t, s, nf, entriesNewestFirst("v", 3, t0), config.InitialUnread)
	fx.entry = entryID(t, s, fx.feed.ID, "v0")
	fx.taggedEntry = entryID(t, s, fx.feed.ID, "v1")
	fx.transcriptEntry = entryID(t, s, fx.feed.ID, "v2")
	var err error
	fx.tag, err = s.AddEntryTag(ctx, fx.taggedEntry, "talks")
	mustNoErr(t, err)
	fx.digest = mustDigest(t, s, "Morning")
	mustSources(t, s, fx.digest.ID, DigestSources{FolderIDs: []int64{fx.folder.ID}, FeedIDs: []int64{fx.feed.ID}, TagIDs: []int64{fx.tag.ID}})
	mustNoErr(t, s.SetDigestIngest(ctx, fx.digest.ID, 420, true))
	mustNoErr(t, s.SetTranscriptsSetting(ctx, true, t0))
	mustNoErr(t, s.RequestTranscript(ctx, fx.transcriptEntry, t0, 100))
	mustNoErr(t, s.SetFavourite(ctx, fx.entry, true))

	// User 2 has a library of its own to aim user 1's ids at.
	fx.u2Folder, err = fx.u2.CreateFolder(ctx, "Mine")
	mustNoErr(t, err)
	fx.u2Feed, err = fx.u2.CreateFeed(ctx, newFeed(fx.u2OwnFeedURL, KindRSS), entriesNewestFirst("o", 2, t0), config.InitialUnread)
	mustNoErr(t, err)
	fx.u2Entry = entryID(t, s, fx.u2Feed.ID, "o0")
	fx.u2Digest, err = fx.u2.CreateDigest(ctx, "Mine")
	mustNoErr(t, err)
	return fx
}

// TestIsolation_ByIDReadsOfAnotherUsersRowsAreNotFound: every read by id of
// user 1's rows, made as user 2, finds nothing.
func TestIsolation_ByIDReadsOfAnotherUsersRowsAreNotFound(t *testing.T) {
	fx := newIsolationFixture(t)
	ctx, u2 := t.Context(), fx.u2
	for name, call := range map[string]func() error{
		"GetFolder":      func() error { _, err := u2.GetFolder(ctx, fx.folder.ID); return err },
		"GetFeed":        func() error { _, err := u2.GetFeed(ctx, fx.feed.ID); return err },
		"GetFeedByURL":   func() error { _, err := u2.GetFeedByURL(ctx, fx.feedURL); return err },
		"FeedEntryStats": func() error { _, err := u2.FeedEntryStats(ctx, fx.feed.ID); return err },
		"GetEntry":       func() error { _, err := u2.GetEntry(ctx, fx.entry); return err },
		"GetTag":         func() error { _, err := u2.GetTag(ctx, fx.tag.ID); return err },
		"GetDigest":      func() error { _, err := u2.GetDigest(ctx, fx.digest.ID); return err },
		"DigestSources":  func() error { _, err := u2.DigestSources(ctx, fx.digest.ID); return err },
		"DigestFeedIDs":  func() error { _, err := u2.DigestFeedIDs(ctx, fx.digest.ID); return err },
		"GetTranscript": func() error {
			mustNoErr(t, fx.s.RecordTranscript(ctx, fx.transcriptEntry, TranscriptResult{Outcome: TranscriptOK,
				Transcript: Transcript{Text: "synthetic"}, Requested: true}))
			if _, err := fx.s.GetTranscript(ctx, fx.transcriptEntry); err != nil {
				t.Fatalf("user 1's own GetTranscript: %v", err)
			}
			_, err := u2.GetTranscript(ctx, fx.transcriptEntry)
			return err
		},
		"FeedTranscripts": func() error { _, err := u2.FeedTranscripts(ctx, fx.feed.ID); return err },
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s as user 2: err = %v, want ErrNotFound", name, err)
		}
	}
	if st, err := u2.TranscriptStateOf(ctx, fx.transcriptEntry); err != nil || st.Status != StatusNone {
		t.Errorf("TranscriptStateOf as user 2 = %+v, %v; want StatusNone", st, err)
	}
	for name, list := range map[string]func() ([]Digest, error){
		"DigestsNamingFolder": func() ([]Digest, error) { return u2.DigestsNamingFolder(ctx, fx.folder.ID) },
		"DigestsNamingTag":    func() ([]Digest, error) { return u2.DigestsNamingTag(ctx, fx.tag.ID) },
	} {
		if got, err := list(); err != nil || len(got) != 0 {
			t.Errorf("%s as user 2 = %v, %v; want none", name, got, err)
		}
	}
}

// TestIsolation_WritesToAnotherUsersRowsChangeNothing: every change by id
// aimed at user 1's rows, made as user 2, is refused with ErrNotFound and
// leaves the database exactly as it was; so is every attempt to tie user
// 2's rows to user 1's.
func TestIsolation_WritesToAnotherUsersRowsChangeNothing(t *testing.T) {
	fx := newIsolationFixture(t)
	ctx, u2, s := t.Context(), fx.u2, fx.s
	before := dumpDB(t, s)
	nf := newFeed("https://new.example/feed", KindRSS)
	nf.FolderID = fx.folder.ID
	offered := func() string { // user 2's form, rendered now
		folders, _ := u2.ListFolders(ctx)
		feeds, _ := u2.ListFeeds(ctx)
		tags, _ := u2.ListTags(ctx)
		return SourcesFingerprint(folders, feeds, tags)
	}
	for name, call := range map[string]func() error{
		"RenameFolder":                 func() error { return u2.RenameFolder(ctx, fx.folder.ID, "x") },
		"DeleteFolder":                 func() error { return u2.DeleteFolder(ctx, fx.folder.ID) },
		"RenameFeed":                   func() error { return u2.RenameFeed(ctx, fx.feed.ID, "x") },
		"MoveFeed out":                 func() error { return u2.MoveFeed(ctx, fx.feed.ID, 0) },
		"MoveFeed into own":            func() error { return u2.MoveFeed(ctx, fx.feed.ID, fx.u2Folder.ID) },
		"MoveFeed own into foreign":    func() error { return u2.MoveFeed(ctx, fx.u2Feed.ID, fx.folder.ID) },
		"SetFeedInterval":              func() error { return u2.SetFeedInterval(ctx, fx.feed.ID, 0) },
		"DeleteFeed":                   func() error { return u2.DeleteFeed(ctx, fx.feed.ID) },
		"ChangeFeedURL":                func() error { return u2.ChangeFeedURL(ctx, fx.feed.ID, fx.feedURL, "https://x.example/", t0, false) },
		"CreateFeed in foreign folder": func() error { _, err := u2.CreateFeed(ctx, nf, nil, 0); return err },
		"SetRead":                      func() error { return u2.SetRead(ctx, fx.entry, true, t0) },
		"SetRead unread":               func() error { return u2.SetRead(ctx, fx.entry, false, t0) },
		"SetLater":                     func() error { return u2.SetLater(ctx, fx.entry, true) },
		"SetFavourite":                 func() error { return u2.SetFavourite(ctx, fx.entry, false) },
		"AddEntryTag":                  func() error { _, err := u2.AddEntryTag(ctx, fx.entry, "talks"); return err },
		"RemoveEntryTag":               func() error { return u2.RemoveEntryTag(ctx, fx.taggedEntry, fx.tag.ID) },
		"RemoveEntryTag own entry":     func() error { return u2.RemoveEntryTag(ctx, fx.u2Entry, fx.tag.ID) },
		"DeleteTag":                    func() error { return u2.DeleteTag(ctx, fx.tag.ID) },
		"RenameDigest":                 func() error { return u2.RenameDigest(ctx, fx.digest.ID, "x") },
		"SetDigestIngest":              func() error { return u2.SetDigestIngest(ctx, fx.digest.ID, 1, true) },
		"DeleteDigest":                 func() error { return u2.DeleteDigest(ctx, fx.digest.ID) },
		"SetDigestSources foreign": func() error {
			return u2.SetDigestSources(ctx, fx.digest.ID, DigestSources{}, offered())
		},
		"SetDigestSources own with foreign feed": func() error {
			return u2.SetDigestSources(ctx, fx.u2Digest.ID, DigestSources{FeedIDs: []int64{fx.feed.ID}}, offered())
		},
		"SetDigestSources own with foreign folder": func() error {
			return u2.SetDigestSources(ctx, fx.u2Digest.ID, DigestSources{FolderIDs: []int64{fx.folder.ID}}, offered())
		},
		"SetDigestSources own with foreign tag": func() error {
			return u2.SetDigestSources(ctx, fx.u2Digest.ID, DigestSources{TagIDs: []int64{fx.tag.ID}}, offered())
		},
		"RequestTranscript":  func() error { return u2.RequestTranscript(ctx, fx.entry, t0, 100) },
		"SetFeedTranscripts": func() error { return u2.SetFeedTranscripts(ctx, fx.feed.ID, false, t0) },
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s as user 2: err = %v, want ErrNotFound", name, err)
		}
		if after := dumpDB(t, s); after != before {
			t.Fatalf("%s as user 2 changed the database:\nbefore:\n%s\nafter:\n%s", name, before, after)
		}
	}
	if deleted, err := u2.DeleteFolderIfEmpty(ctx, fx.folder.ID); err != nil || deleted {
		t.Errorf("DeleteFolderIfEmpty as user 2 = %v, %v; want false", deleted, err)
	}
	// An empty folder of user 1 is safe too.
	empty := mustFolder(t, s, "Empty")
	before = dumpDB(t, s)
	if deleted, err := u2.DeleteFolderIfEmpty(ctx, empty.ID); err != nil || deleted {
		t.Errorf("DeleteFolderIfEmpty(empty) as user 2 = %v, %v; want false", deleted, err)
	}
	for _, sc := range allScopes(fx)[1:] {
		if n, err := u2.MarkScopeReadUpTo(ctx, sc, 1<<40, t0); err != nil || n != 0 {
			t.Errorf("MarkScopeReadUpTo(%+v) as user 2 = %d, %v; want 0", sc, n, err)
		}
	}
	if after := dumpDB(t, s); after != before {
		t.Fatalf("user 2 changed user 1's rows:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	// All marks user 2's own entries, and only those.
	if n, err := u2.MarkScopeReadUpTo(ctx, Scope{Kind: ScopeAll}, 1<<40, t0); err != nil || n != 2 {
		t.Errorf("MarkScopeReadUpTo(all) as user 2 = %d, %v; want its own 2 unread entries", n, err)
	}
	if n := countRows(t, s, "entries", "feed_id = ? AND is_read = 0", fx.feed.ID); n != 3 {
		t.Errorf("user 1 has %d unread entries after user 2 marked all read, want 3", n)
	}
}

// allScopes is every scope, aimed at user 1's folder, feed, tag and digest
// where it takes an id.
func allScopes(fx *isolationFixture) []Scope {
	return []Scope{
		{Kind: ScopeAll}, {Kind: ScopeWatchLater}, {Kind: ScopeReadLater}, {Kind: ScopeFavourites},
		{Kind: ScopeFolder, ID: fx.folder.ID}, {Kind: ScopeFolder, ID: fx.folder.ID, FeedKind: KindYouTube},
		{Kind: ScopeFeed, ID: fx.feed.ID}, {Kind: ScopeTag, ID: fx.tag.ID}, {Kind: ScopeDigest, ID: fx.digest.ID},
	}
}

// TestIsolation_ListsAndCountsShowOnlyTheUsersOwnRows: user 2 sees its own
// library and nothing of user 1's, in every list, scope and count.
func TestIsolation_ListsAndCountsShowOnlyTheUsersOwnRows(t *testing.T) {
	fx := newIsolationFixture(t)
	ctx, u2 := t.Context(), fx.u2
	if got, err := u2.ListFolders(ctx); err != nil || len(got) != 1 || got[0].ID != fx.u2Folder.ID {
		t.Errorf("ListFolders = %+v, %v; want only Mine", got, err)
	}
	if got, err := u2.ListFeeds(ctx); err != nil || len(got) != 1 || got[0].ID != fx.u2Feed.ID {
		t.Errorf("ListFeeds = %+v, %v; want only its own feed", got, err)
	}
	if got, err := u2.ListTags(ctx); err != nil || len(got) != 0 {
		t.Errorf("ListTags = %+v, %v; want none", got, err)
	}
	if got, err := u2.SuggestTags(ctx, "t", 10); err != nil || len(got) != 0 {
		t.Errorf("SuggestTags = %+v, %v; want none", got, err)
	}
	if got, err := u2.ListDigests(ctx); err != nil || len(got) != 1 || got[0].ID != fx.u2Digest.ID {
		t.Errorf("ListDigests = %+v, %v; want only Mine", got, err)
	}
	for _, sc := range allScopes(fx) {
		for _, unread := range []bool{false, true} {
			p, err := u2.ListEntries(ctx, ListQuery{Scope: sc, UnreadOnly: unread, Limit: config.ScopePageSize})
			mustNoErr(t, err)
			for _, e := range p.Entries {
				if e.FeedID != fx.u2Feed.ID {
					t.Errorf("ListEntries(%+v) as user 2 lists entry %d of feed %d", sc, e.ID, e.FeedID)
				}
			}
			if sc.Kind != ScopeAll && len(p.Entries) != 0 {
				t.Errorf("ListEntries(%+v) as user 2 = %d entries, want none", sc, len(p.Entries))
			}
		}
	}
	c, err := u2.UnreadCounts(ctx)
	mustNoErr(t, err)
	if c.All != 2 || len(c.ByFeed) != 1 || c.ByFeed[fx.u2Feed.ID] != 2 || len(c.ByFolder) != 0 || len(c.ByDigest) != 0 {
		t.Errorf("UnreadCounts as user 2 = %+v; want its own 2 unread only", c)
	}
	c1, err := fx.s.UnreadCounts(ctx)
	mustNoErr(t, err)
	if c1.All != 3 || c1.ByFeed[fx.u2Feed.ID] != 0 || c1.ByDigest[fx.digest.ID] != 3 {
		t.Errorf("UnreadCounts as user 1 = %+v; want its own 3 unread, digest included", c1)
	}
	if id, err := u2.MaxEntryID(ctx); err != nil || id != entryID(t, fx.s, fx.u2Feed.ID, "o0") && id != entryID(t, fx.s, fx.u2Feed.ID, "o1") {
		t.Errorf("MaxEntryID as user 2 = %d, %v; want the largest of its own entries", id, err)
	}
	if id, err := fx.s.ForUser(3).MaxEntryID(ctx); err != nil || id != 0 {
		t.Errorf("MaxEntryID of a user without entries = %d, %v; want 0", id, err)
	}
}

// TestIsolation_NamesURLsAndSettingsArePerUser: two users may use the same
// folder, tag and digest names and follow the same URL; each has its own
// transcript setting, and one user's setting never lets another user's
// queued transcripts through or holds them up.
func TestIsolation_NamesURLsAndSettingsArePerUser(t *testing.T) {
	fx := newIsolationFixture(t)
	ctx, u2, s := t.Context(), fx.u2, fx.s
	if _, err := u2.CreateFolder(ctx, "VIDEOS"); err != nil {
		t.Errorf("CreateFolder(VIDEOS) as user 2: %v", err)
	}
	if _, err := u2.CreateDigest(ctx, "morning"); err != nil {
		t.Errorf("CreateDigest(morning) as user 2: %v", err)
	}
	same, err := u2.CreateFeed(ctx, newFeed(fx.feedURL, KindYouTube), entriesNewestFirst("v", 3, t0), config.InitialUnread)
	if err != nil || same.ID == fx.feed.ID || same.UserID != 2 {
		t.Fatalf("CreateFeed(same URL) as user 2 = %+v, %v; want a feed of its own", same, err)
	}
	if _, err := u2.CreateFeed(ctx, newFeed(fx.feedURL, KindYouTube), nil, 0); !errors.Is(err, ErrConflict) {
		t.Errorf("CreateFeed(same URL twice) as user 2: err = %v, want ErrConflict", err)
	}
	tag, err := u2.AddEntryTag(ctx, entryID(t, s, same.ID, "v0"), "TALKS")
	if err != nil || tag.ID == fx.tag.ID {
		t.Errorf("AddEntryTag(TALKS) as user 2 = %+v, %v; want a tag of its own", tag, err)
	}
	if got, err := u2.GetFeedByURL(ctx, fx.feedURL); err != nil || got.ID != same.ID {
		t.Errorf("GetFeedByURL as user 2 = %+v, %v; want its own feed", got, err)
	}

	// User 1's setting is on, user 2's off: user 2's queued transcript is
	// frozen, user 1's is next, whatever their order.
	if on, err := u2.TranscriptsSetting(ctx); err != nil || on {
		t.Errorf("TranscriptsSetting as user 2 = %v, %v; want off", on, err)
	}
	early := entryID(t, s, same.ID, "v1")
	mustNoErr(t, u2.RequestTranscript(ctx, early, t0.Add(-time.Hour), 100))
	job, ok, err := s.NextTranscript(ctx)
	if err != nil || !ok || job.EntryID != fx.transcriptEntry || job.UserID != 1 {
		t.Errorf("NextTranscript = %+v, %v, %v; want user 1's entry %d", job, ok, err, fx.transcriptEntry)
	}
	mustNoErr(t, u2.SetTranscriptsSetting(ctx, true, t0))
	mustNoErr(t, s.SetTranscriptsSetting(ctx, false, t0))
	job, ok, err = s.NextTranscript(ctx)
	if err != nil || !ok || job.EntryID != early || job.UserID != 2 {
		t.Errorf("NextTranscript = %+v, %v, %v; want user 2's entry %d", job, ok, err, early)
	}
	if on, _ := s.TranscriptsSetting(ctx); on {
		t.Error("user 1's setting is on after turning it off")
	}
	if on, _ := u2.TranscriptsSetting(ctx); !on {
		t.Error("user 2's setting is off after turning it on")
	}

	// A poll of user 2's feed queues by user 2's switches only.
	mustNoErr(t, u2.SetTranscriptsSetting(ctx, false, t0))
	mustNoErr(t, s.SetTranscriptsSetting(ctx, true, t0))
	n, err := s.RecordFetchSuccess(ctx, FetchSuccess{FeedID: same.ID, FetchedAt: t0, QueueTranscripts: true,
		Entries: []NewEntry{entryAt("yt:video:new", t0)}})
	if err != nil || n != 1 {
		t.Fatalf("RecordFetchSuccess = %d, %v", n, err)
	}
	if st, _ := u2.TranscriptStateOf(ctx, entryID(t, s, same.ID, "yt:video:new")); st.Status != StatusNone {
		t.Errorf("a poll queued user 2's video while user 2's setting is off: %+v", st)
	}
}
