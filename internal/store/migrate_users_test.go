package store

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/giacomomicoli/feedreader/migrations"
)

// populate0007 fills a database at version 7 with one of everything: two
// folders, three feeds (one pending, one in a folder a digest names), entries
// with every flag, tags, a transcript, a digest naming a feed, a folder and a
// tag, the global transcript switch turned on and the server's recorded.
func populate0007(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO folders (id, name, name_key, position) VALUES (1, 'Videos', 'videos', 0), (4, 'Blogs', 'blogs', 1)`,
		`INSERT INTO feeds (id, kind, url, title, folder_id, created_at, ttl_sec, error_count, last_error,
				initial_pending, transcripts_enabled, interval_sec, etag, next_fetch_at) VALUES
			(1, 'youtube', 'https://www.youtube.com/feeds/videos.xml?channel_id=UCsynthetic000000000000', 'Channel', 1, 5, 0, 0, NULL, 0, 0, 1800, '"e1"', 100),
			(2, 'rss', 'https://b.example/feed', 'Blog', 4, 6, 3600, 2, 'HTTP 503', 0, 1, NULL, NULL, 200),
			(7, 'youtube', 'https://www.youtube.com/feeds/videos.xml?channel_id=UCsynthetic000000000001', 'Pending', NULL, 7, 0, 1, 'HTTP 404', 1, 1, NULL, NULL, 0)`,
		`INSERT INTO entries (id, feed_id, guid, url, title, published_at, fetched_at, is_read, is_later, is_favourite, read_at) VALUES
			(1, 1, 'yt:video:aaaaaaaaaaa', 'https://www.youtube.com/watch?v=aaaaaaaaaaa', 'V1', 10, 10, 1, 0, 1, 11),
			(9, 1, 'yt:video:bbbbbbbbbbb', 'https://www.youtube.com/watch?v=bbbbbbbbbbb', 'V2', 20, 20, 0, 1, 0, NULL),
			(12, 2, 'p1', 'https://b.example/p1', 'P1', 30, 30, 0, 0, 0, NULL)`,
		`INSERT INTO tags (id, name, name_key) VALUES (1, 'Talks', 'talks'), (3, 'later', 'later')`,
		`INSERT INTO entry_tags (entry_id, tag_id) VALUES (9, 1), (12, 1), (12, 3)`,
		`INSERT INTO entry_transcripts (entry_id, status, lang, text, queued_at, due_at, updated_at)
			VALUES (9, 'ok', 'en', 'synthetic transcript', 20, 20, 21)`,
		`INSERT INTO transcript_pause (id, paused_until, refusals) VALUES (1, 500, 2)`,
		`INSERT INTO digests (id, name, name_key, ingest_minute, position, created_at) VALUES (2, 'Morning', 'morning', 420, 0, 8)`,
		`INSERT INTO digest_feeds (digest_id, feed_id) VALUES (2, 1)`,
		`INSERT INTO digest_folders (digest_id, folder_id) VALUES (2, 4)`,
		`INSERT INTO digest_tags (digest_id, tag_id) VALUES (2, 3)`,
		`INSERT INTO app_settings (key, value) VALUES ('transcripts', '1'), ('transcripts_server', '0')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// TestMigrate_From0007GivesEverythingToAnUnclaimedUser1 upgrades a populated
// database: every row is kept with its id and values and belongs to user 1,
// an unclaimed administrator; the global transcript switch becomes user 1's
// setting and the server's stays where it was; nothing cascaded away.
func TestMigrate_From0007GivesEverythingToAnUnclaimedUser1(t *testing.T) {
	db := rawDB(t)
	migrateTo(t, db, 7)
	populate0007(t, db)
	if err := migrate(t.Context(), db, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if v := userVersion(t, db); v < 8 {
		t.Fatalf("user_version = %d, want at least 8", v)
	}

	var users, admin int
	var username, hash sql.NullString
	mustNoErr(t, db.QueryRow(`SELECT count(*) FROM users`).Scan(&users))
	mustNoErr(t, db.QueryRow(`SELECT username, password_hash, is_admin FROM users WHERE id = 1`).Scan(&username, &hash, &admin))
	if users != 1 || username.Valid || hash.Valid || admin != 1 {
		t.Errorf("users = %d, user 1 = (%v, %v, admin %d); want one unclaimed administrator", users, username, hash, admin)
	}

	counts := map[string]int{}
	for _, table := range []string{"folders", "feeds", "entries", "tags", "entry_tags", "entry_transcripts",
		"digests", "digest_feeds", "digest_folders", "digest_tags", "transcript_pause", "sessions", "invites"} {
		counts[table] = countRows(t, asUser1(&SQLite{db: db}), table, "")
	}
	want := map[string]int{"folders": 2, "feeds": 3, "entries": 3, "tags": 2, "entry_tags": 3, "entry_transcripts": 1,
		"digests": 1, "digest_feeds": 1, "digest_folders": 1, "digest_tags": 1, "transcript_pause": 1, "sessions": 0, "invites": 0}
	for table, n := range want {
		if counts[table] != n {
			t.Errorf("%s: %d rows, want %d", table, counts[table], n)
		}
	}
	for _, table := range []string{"folders", "feeds", "tags", "digests"} {
		if n := countRows(t, asUser1(&SQLite{db: db}), table, "user_id <> 1"); n != 0 {
			t.Errorf("%s: %d rows not owned by user 1", table, n)
		}
	}

	// Values and ids survive the rebuilds.
	var (
		folderID, interval, transcriptsOn, errCount, pending, ttl, next sql.NullInt64
		etag, lastErr                                                   sql.NullString
	)
	mustNoErr(t, db.QueryRow(`SELECT folder_id, interval_sec, transcripts_enabled, etag, next_fetch_at FROM feeds WHERE id = 1`).Scan(
		&folderID, &interval, &transcriptsOn, &etag, &next))
	if folderID.Int64 != 1 || interval.Int64 != 1800 || transcriptsOn.Int64 != 0 || etag.String != `"e1"` || next.Int64 != 100 {
		t.Errorf("feed 1 = folder %v, interval %v, transcripts %v, etag %v, next %v", folderID, interval, transcriptsOn, etag, next)
	}
	mustNoErr(t, db.QueryRow(`SELECT error_count, last_error, ttl_sec FROM feeds WHERE id = 2`).Scan(&errCount, &lastErr, &ttl))
	if errCount.Int64 != 2 || lastErr.String != "HTTP 503" || ttl.Int64 != 3600 {
		t.Errorf("feed 2 = errors %v, last error %v, ttl %v", errCount, lastErr, ttl)
	}
	mustNoErr(t, db.QueryRow(`SELECT initial_pending FROM feeds WHERE id = 7`).Scan(&pending))
	if pending.Int64 != 1 {
		t.Errorf("feed 7 initial_pending = %v, want 1", pending)
	}
	var ingest sql.NullInt64
	mustNoErr(t, db.QueryRow(`SELECT ingest_minute FROM digests WHERE id = 2`).Scan(&ingest))
	if ingest.Int64 != 420 {
		t.Errorf("digest 2 ingest_minute = %v, want 420", ingest)
	}

	// Settings: the global switch is user 1's now; the server's stays.
	var userSetting, serverSetting string
	mustNoErr(t, db.QueryRow(`SELECT value FROM user_settings WHERE user_id = 1 AND key = 'transcripts'`).Scan(&userSetting))
	mustNoErr(t, db.QueryRow(`SELECT value FROM app_settings WHERE key = 'transcripts_server'`).Scan(&serverSetting))
	if userSetting != "1" || serverSetting != "0" {
		t.Errorf("user setting = %q, server setting = %q; want 1 and 0", userSetting, serverSetting)
	}
	if n := countRows(t, asUser1(&SQLite{db: db}), "app_settings", "key = 'transcripts'"); n != 0 {
		t.Errorf("app_settings still holds the global transcript switch")
	}

	// New rows never reuse the ids of the migrated ones.
	for _, q := range []string{
		`INSERT INTO users (username, username_key, password_hash, created_at) VALUES ('b', 'b', 'x', 0)`,
		`DELETE FROM feeds WHERE id = 7`,
		`INSERT INTO feeds (user_id, kind, url, title, created_at) VALUES (2, 'rss', 'https://b.example/feed', 'Same URL, other user', 0)`,
		`INSERT INTO folders (user_id, name, name_key) VALUES (2, 'VIDEOS', 'videos')`,
		`INSERT INTO tags (user_id, name, name_key) VALUES (2, 'talks', 'talks')`,
		`INSERT INTO digests (user_id, name, name_key, created_at) VALUES (2, 'morning', 'morning', 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v (names and URLs are unique per user only)", q, err)
		}
	}
	var newFeed int64
	mustNoErr(t, db.QueryRow(`SELECT id FROM feeds WHERE user_id = 2`).Scan(&newFeed))
	if newFeed <= 7 {
		t.Errorf("new feed id = %d, want > 7 (ids are never reused)", newFeed)
	}
	if _, err := db.Exec(`INSERT INTO folders (user_id, name, name_key) VALUES (1, 'videos', 'videos')`); err == nil {
		t.Error("a second folder named videos for user 1 was accepted")
	}
	foreignKeysOnEveryConn(t, db, 4)
}

// TestMigrate_EmptyDatabaseStartsWithAnUnclaimedUser1: a new install starts
// the same way as an upgraded one.
func TestMigrate_EmptyDatabaseStartsWithAnUnclaimedUser1(t *testing.T) {
	db := rawDB(t)
	if err := migrate(t.Context(), db, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var id, admin int
	var username, hash sql.NullString
	mustNoErr(t, db.QueryRow(`SELECT id, username, password_hash, is_admin FROM users`).Scan(&id, &username, &hash, &admin))
	if id != 1 || username.Valid || hash.Valid || admin != 1 {
		t.Errorf("user = (%d, %v, %v, admin %d); want user 1, an unclaimed administrator", id, username, hash, admin)
	}
	for _, table := range []string{"feeds", "folders", "tags", "digests", "sessions", "invites", "user_settings"} {
		if n := countRows(t, asUser1(&SQLite{db: db}), table, ""); n != 0 {
			t.Errorf("%s: %d rows, want none", table, n)
		}
	}
}

// TestMigrate_OwnershipTriggersRefuseCrossUserLinks: whatever the store
// does, the database refuses rows that tie two users' rows together and
// changes of owner.
func TestMigrate_OwnershipTriggersRefuseCrossUserLinks(t *testing.T) {
	db := rawDB(t)
	migrateTo(t, db, 7)
	populate0007(t, db)
	if err := migrate(t.Context(), db, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO users (id, username, username_key, password_hash, created_at) VALUES (2, 'b', 'b', 'x', 0)`,
		`INSERT INTO folders (id, user_id, name, name_key) VALUES (50, 2, 'Mine', 'mine')`,
		`INSERT INTO feeds (id, user_id, kind, url, title, created_at) VALUES (50, 2, 'rss', 'https://c.example/feed', 'C', 0)`,
		`INSERT INTO entries (id, feed_id, guid, title, published_at, fetched_at) VALUES (50, 50, 'c1', 'C1', 1, 1)`,
		`INSERT INTO tags (id, user_id, name, name_key) VALUES (50, 2, 'mine', 'mine')`,
		`INSERT INTO digests (id, user_id, name, name_key, created_at) VALUES (50, 2, 'Mine', 'mine', 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, q := range []string{
		`INSERT INTO feeds (user_id, kind, url, title, folder_id, created_at) VALUES (2, 'rss', 'https://d.example/', 'D', 1, 0)`,
		`UPDATE feeds SET folder_id = 50 WHERE id = 1`,
		`INSERT INTO entry_tags (entry_id, tag_id) VALUES (50, 1)`,
		`INSERT INTO entry_tags (entry_id, tag_id) VALUES (1, 50)`,
		`INSERT INTO digest_feeds (digest_id, feed_id) VALUES (50, 1)`,
		`INSERT INTO digest_folders (digest_id, folder_id) VALUES (2, 50)`,
		`INSERT INTO digest_tags (digest_id, tag_id) VALUES (50, 3)`,
		`UPDATE feeds SET user_id = 2 WHERE id = 1`,
		`UPDATE folders SET user_id = 2 WHERE id = 1`,
		`UPDATE tags SET user_id = 2 WHERE id = 1`,
		`UPDATE digests SET user_id = 2 WHERE id = 2`,
		`UPDATE entries SET feed_id = 50 WHERE id = 1`,
	} {
		_, err := db.Exec(q)
		if !errors.Is(classify(err), ErrNotFound) {
			t.Errorf("%s: err = %v, want a refusal classified as ErrNotFound", q, err)
		}
	}
	// Same-user links still work.
	if _, err := db.Exec(`INSERT INTO digest_feeds (digest_id, feed_id) VALUES (50, 50)`); err != nil {
		t.Errorf("same-user digest membership: %v", err)
	}
}

// TestMigrate_KeepsDigestIDsNeverReused: digest ids were AUTOINCREMENT
// before 0008, so the rebuild must keep the old high-water mark, whether or
// not any digest is left.
func TestMigrate_KeepsDigestIDsNeverReused(t *testing.T) {
	for _, keep := range []bool{true, false} {
		db := rawDB(t)
		migrateTo(t, db, 7)
		for _, q := range []string{
			`INSERT INTO digests (id, name, name_key, created_at) VALUES (3, 'A', 'a', 0), (9, 'B', 'b', 0)`,
			`DELETE FROM digests WHERE id = 9`,
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		if !keep {
			if _, err := db.Exec(`DELETE FROM digests`); err != nil {
				t.Fatal(err)
			}
		}
		if err := migrate(t.Context(), db, migrations.FS); err != nil {
			t.Fatalf("migrate: %v", err)
		}
		var id int64
		if err := db.QueryRow(`INSERT INTO digests (user_id, name, name_key, created_at) VALUES (1, 'C', 'c', 0) RETURNING id`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if id <= 9 {
			t.Errorf("keep %v: new digest id = %d, want > 9 (the deleted maximum)", keep, id)
		}
	}
}

// TestMigrate_EntryTagsAreNeverUpdated: an entry_tags row could otherwise be
// pointed at another user's entry or tag without the insert trigger seeing it.
func TestMigrate_EntryTagsAreNeverUpdated(t *testing.T) {
	db := rawDB(t)
	migrateTo(t, db, 7)
	populate0007(t, db)
	if err := migrate(t.Context(), db, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := db.Exec(`UPDATE entry_tags SET tag_id = 3 WHERE entry_id = 9`); !errors.Is(classify(err), ErrNotFound) {
		t.Errorf("update entry_tags: err = %v, want a refusal", err)
	}
}
