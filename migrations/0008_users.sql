-- Accounts: several people share one server, each with their own feeds,
-- folders, tags, digests and settings. Nothing a user owns is shared with
-- another user: two users following the same URL have two feed rows, each
-- polled and read on its own.
--
-- users: an account. A row whose username and password_hash are NULL is
-- unclaimed: nobody can sign in as it until the setup flow sets both. This
-- migration creates user 1, an unclaimed administrator, and gives it every
-- existing row, so an upgraded server keeps all its data and a new one starts
-- the same way: the first person through the setup flow owns user 1.
-- username keeps the spelling shown, username_key (store.foldName) carries
-- the case-insensitive uniqueness. password_hash is an argon2id hash in the
-- PHC string format, never a password.
--
-- sessions: signed-in browsers. token_hash is the SHA-256 of the random token
-- in the session cookie: the database never holds a usable token. A session
-- ends at expires_at, or earlier once seen_at (the last request, written at
-- most every few minutes) is too old.
--
-- invites: single-use sign-up links an administrator creates. token_hash is
-- the SHA-256 of the token in the link; the token itself is shown once and
-- never stored. An invite is spent when used_at is set.
--
-- user_settings: the settings a user changes from the UI, one row per key;
-- a missing key has its default. app_settings keeps the server's own
-- (transcripts_server); the global transcript switch moves here as user 1's.
--
-- feeds, folders, tags and digests gain user_id. Names (and feed URLs) are
-- unique per user. The tables are rebuilt because SQLite cannot change a
-- UNIQUE constraint in place; their ids become AUTOINCREMENT so that an id
-- never names a row of one user and later a row of another (a page or form
-- left open, a poll in flight). The store runs migrations with foreign keys
-- off, so dropping the old tables does not fire their ON DELETE actions, and
-- checks every foreign key before committing.
--
-- Entries, entry tags, transcripts and digest memberships belong to the user
-- of the rows they hang off. The triggers at the end refuse a row that would
-- tie together rows of two users (a feed in another user's folder, a tag of
-- another user on an entry, a digest naming another user's source) and a
-- change of owner: the store checks this itself, the triggers are the
-- backstop.

CREATE TABLE users (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,  -- never reused
  username      TEXT,                   -- as entered; NULL = unclaimed
  username_key  TEXT UNIQUE,            -- case-folded username (store.foldName)
  password_hash TEXT,                   -- argon2id, PHC string format
  is_admin      INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1)),
  created_at    INTEGER NOT NULL,
  CHECK ((username IS NULL) = (username_key IS NULL)),
  CHECK ((username IS NULL) = (password_hash IS NULL))
);
INSERT INTO users (id, is_admin, created_at) VALUES (1, 1, CAST(strftime('%s', 'now') AS INTEGER));

CREATE TABLE sessions (
  token_hash  BLOB PRIMARY KEY,         -- SHA-256 of the cookie's token
  user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at  INTEGER NOT NULL,
  seen_at     INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX sessions_user    ON sessions(user_id);
CREATE INDEX sessions_expires ON sessions(expires_at);

CREATE TABLE invites (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash  BLOB NOT NULL UNIQUE,     -- SHA-256 of the link's token
  created_by  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at  INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  used_at     INTEGER,                  -- NULL = not used yet
  used_by     INTEGER REFERENCES users(id) ON DELETE SET NULL
);
CREATE INDEX invites_created_by ON invites(created_by);

CREATE TABLE user_settings (
  user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  key      TEXT NOT NULL,
  value    TEXT NOT NULL,
  PRIMARY KEY (user_id, key)
) WITHOUT ROWID;
INSERT INTO user_settings (user_id, key, value)
  SELECT 1, key, value FROM app_settings WHERE key = 'transcripts';
DELETE FROM app_settings WHERE key = 'transcripts';

-- Folders ---------------------------------------------------------------

CREATE TABLE folders_new (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,  -- never reused
  user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name      TEXT NOT NULL,           -- as entered by the user
  name_key  TEXT NOT NULL,           -- case-folded name (store.foldName)
  position  INTEGER NOT NULL DEFAULT 0,
  UNIQUE (user_id, name_key)
);
INSERT INTO folders_new (id, user_id, name, name_key, position)
  SELECT id, 1, name, name_key, position FROM folders;
DROP TABLE folders;
ALTER TABLE folders_new RENAME TO folders;

-- Feeds -----------------------------------------------------------------

CREATE TABLE feeds_new (
  id                  INTEGER PRIMARY KEY AUTOINCREMENT,  -- never reused
  user_id             INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind                TEXT NOT NULL CHECK (kind IN ('rss','youtube')),
  url                 TEXT NOT NULL,
  site_url            TEXT,
  title               TEXT NOT NULL,
  original_title      TEXT,
  icon_url            TEXT,
  folder_id           INTEGER REFERENCES folders(id) ON DELETE SET NULL,
  etag                TEXT,
  last_modified       TEXT,
  last_fetched_at     INTEGER,
  next_fetch_at       INTEGER NOT NULL DEFAULT 0,  -- 0 = due immediately
  interval_sec        INTEGER,                     -- NULL = use global poll interval
  error_count         INTEGER NOT NULL DEFAULT 0,
  last_error          TEXT,
  created_at          INTEGER NOT NULL,
  ttl_sec             INTEGER NOT NULL DEFAULT 0,
  initial_pending     INTEGER NOT NULL DEFAULT 0 CHECK (initial_pending IN (0, 1)),
  transcripts_enabled INTEGER NOT NULL DEFAULT 1 CHECK (transcripts_enabled IN (0, 1)),
  UNIQUE (user_id, url)
);
INSERT INTO feeds_new (id, user_id, kind, url, site_url, title, original_title, icon_url, folder_id,
    etag, last_modified, last_fetched_at, next_fetch_at, interval_sec, error_count, last_error,
    created_at, ttl_sec, initial_pending, transcripts_enabled)
  SELECT id, 1, kind, url, site_url, title, original_title, icon_url, folder_id,
    etag, last_modified, last_fetched_at, next_fetch_at, interval_sec, error_count, last_error,
    created_at, ttl_sec, initial_pending, transcripts_enabled
  FROM feeds;
DROP TABLE feeds;
ALTER TABLE feeds_new RENAME TO feeds;
CREATE INDEX feeds_next_fetch ON feeds(next_fetch_at);
CREATE INDEX feeds_folder     ON feeds(folder_id);

-- Tags ------------------------------------------------------------------

CREATE TABLE tags_new (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,  -- never reused
  user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name      TEXT NOT NULL,           -- as entered by the user
  name_key  TEXT NOT NULL,           -- case-folded name (store.foldName)
  UNIQUE (user_id, name_key)
);
INSERT INTO tags_new (id, user_id, name, name_key)
  SELECT id, 1, name, name_key FROM tags;
DROP TABLE tags;
ALTER TABLE tags_new RENAME TO tags;

-- Digests ---------------------------------------------------------------

CREATE TABLE digests_new (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,  -- never reused
  user_id       INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name          TEXT NOT NULL,           -- as entered by the user
  name_key      TEXT NOT NULL,           -- case-folded name (store.foldName)
  ingest_minute INTEGER CHECK (ingest_minute BETWEEN 0 AND 1439),
  position      INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  UNIQUE (user_id, name_key)
);
INSERT INTO digests_new (id, user_id, name, name_key, ingest_minute, position, created_at)
  SELECT id, 1, name, name_key, ingest_minute, position, created_at FROM digests;
-- Digest ids were already never reused: carry the old table's high-water
-- mark over, or a digest deleted above the largest id left would hand its id
-- out again.
INSERT INTO sqlite_sequence (name, seq)
  SELECT 'digests_new', seq FROM sqlite_sequence WHERE name = 'digests'
   AND NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'digests_new');
UPDATE sqlite_sequence SET seq = max(seq, (SELECT seq FROM sqlite_sequence WHERE name = 'digests'))
  WHERE name = 'digests_new';
DROP TABLE digests;
ALTER TABLE digests_new RENAME TO digests;

-- Ownership backstops ---------------------------------------------------

CREATE TRIGGER feeds_folder_owner_insert BEFORE INSERT ON feeds
  WHEN NEW.folder_id IS NOT NULL
   AND (SELECT user_id FROM folders WHERE id = NEW.folder_id) IS NOT NEW.user_id
BEGIN SELECT RAISE(ABORT, 'feed and folder belong to different users'); END;

CREATE TRIGGER feeds_folder_owner_update BEFORE UPDATE OF folder_id ON feeds
  WHEN NEW.folder_id IS NOT NULL
   AND (SELECT user_id FROM folders WHERE id = NEW.folder_id) IS NOT NEW.user_id
BEGIN SELECT RAISE(ABORT, 'feed and folder belong to different users'); END;

CREATE TRIGGER entry_tags_owner BEFORE INSERT ON entry_tags
  WHEN (SELECT f.user_id FROM entries e JOIN feeds f ON f.id = e.feed_id WHERE e.id = NEW.entry_id)
       IS NOT (SELECT user_id FROM tags WHERE id = NEW.tag_id)
BEGIN SELECT RAISE(ABORT, 'entry and tag belong to different users'); END;

CREATE TRIGGER entry_tags_fixed BEFORE UPDATE ON entry_tags
BEGIN SELECT RAISE(ABORT, 'entry tags are added and removed, never changed'); END;

CREATE TRIGGER digest_feeds_owner BEFORE INSERT ON digest_feeds
  WHEN (SELECT user_id FROM digests WHERE id = NEW.digest_id)
       IS NOT (SELECT user_id FROM feeds WHERE id = NEW.feed_id)
BEGIN SELECT RAISE(ABORT, 'digest and feed belong to different users'); END;

CREATE TRIGGER digest_folders_owner BEFORE INSERT ON digest_folders
  WHEN (SELECT user_id FROM digests WHERE id = NEW.digest_id)
       IS NOT (SELECT user_id FROM folders WHERE id = NEW.folder_id)
BEGIN SELECT RAISE(ABORT, 'digest and folder belong to different users'); END;

CREATE TRIGGER digest_tags_owner BEFORE INSERT ON digest_tags
  WHEN (SELECT user_id FROM digests WHERE id = NEW.digest_id)
       IS NOT (SELECT user_id FROM tags WHERE id = NEW.tag_id)
BEGIN SELECT RAISE(ABORT, 'digest and tag belong to different users'); END;

CREATE TRIGGER feeds_owner_fixed BEFORE UPDATE OF user_id ON feeds
  WHEN NEW.user_id IS NOT OLD.user_id
BEGIN SELECT RAISE(ABORT, 'a feed cannot change owner'); END;

CREATE TRIGGER folders_owner_fixed BEFORE UPDATE OF user_id ON folders
  WHEN NEW.user_id IS NOT OLD.user_id
BEGIN SELECT RAISE(ABORT, 'a folder cannot change owner'); END;

CREATE TRIGGER tags_owner_fixed BEFORE UPDATE OF user_id ON tags
  WHEN NEW.user_id IS NOT OLD.user_id
BEGIN SELECT RAISE(ABORT, 'a tag cannot change owner'); END;

CREATE TRIGGER digests_owner_fixed BEFORE UPDATE OF user_id ON digests
  WHEN NEW.user_id IS NOT OLD.user_id
BEGIN SELECT RAISE(ABORT, 'a digest cannot change owner'); END;

CREATE TRIGGER entries_feed_fixed BEFORE UPDATE OF feed_id ON entries
  WHEN NEW.feed_id IS NOT OLD.feed_id
BEGIN SELECT RAISE(ABORT, 'an entry cannot move to another feed'); END;
