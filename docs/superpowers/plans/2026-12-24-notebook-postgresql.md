# Notebook PostgreSQL Migration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move every relational table of the notebook service from SQLite to PostgreSQL 17, make `note_tags` the only authority for note–tag associations, and keep the HTTP/UI/share contract unchanged.

**Architecture:** `internal/store` switches to `pgx/v5/stdlib` with `schema_migrations` and a single PG schema v1; `note.md` keeps only content front matter while tags/links live in PG; `serve`/`reindex`/`backup`/`restore`/`purge` never open SQLite; one-shot `notebook migrate-sqlite` imports the old DB and strips `tagIds`; snapshots become `pg_dump` + notes tar + manifest v2.

**Tech Stack:** Go 1.22, PostgreSQL 17 (VPS Docker `postgres17`), `github.com/jackc/pgx/v5/stdlib`, `pg_dump`/`pg_restore`/`psql` 17, existing `yaml.v3`/zstd.

**Spec:** `docs/superpowers/specs/2026-12-24-notebook-postgresql-design.md`

**Spec deviations to report to the user (approved design predates these details):**
1. The spec says "9 张表", but schema v7 already added `settings` (upload policy). Migration and backups cover **10 tables** (`settings` included).
2. The restore log is stored **beside** the data dir as `<dataDir>.restore.json`, because the final step renames the data dir itself (a log inside it would move away with the old directory).
3. `pg_restore --single-transaction` cannot carry an extra `UPDATE`. Restore therefore emits SQL with `pg_restore --clean --if-exists --no-owner --no-privileges -f restore.sql`, appends the revoke `UPDATE`, and applies it with `psql --single-transaction --set ON_ERROR_STOP=1`. This keeps "revoke in the same transaction as restore" and requires `psql` (part of the PG17 client tools) in addition to `pg_dump`/`pg_restore`.

## Global Constraints

Verbatim from the spec §约束:

- PG17 已以 Docker 容器 `postgres17` 运行在 VPS 的 `127.0.0.1:5432`，系统 PG16 已停用；服务以 `ubuntu` 账号运行，只能走 TCP（SCRAM）连本地端口。
- Go 1.22；当前只有 `modernc.org/sqlite` 一个数据库依赖，需要引入 PG 驱动。
- 服务仍单实例：数据目录 flock、进程内 `tagLocks`/笔记锁与备份脚本「停服务再备份」的模式保留。
- `note.md` 的 front-matter 仍保留 `id`、`title`、`owner`、`createdAt`、`updatedAt`、`revision`、`deletedAt`；只有 `tagIds` 移出。
- 现有 SQLite 查询全部使用 `?` 占位符；现有时间列是固定宽度 RFC3339 文本，布尔是 0/1 整数。
- 仓库无 CI 配置；测试目前每个用例开一个临时 SQLite 文件。

## Review Focus

Each item is the failure mode most likely to slip past the obvious tests; each must have a dedicated test in the task named.

1. **Tag write after file commit** (Task 3): a `tagIds`-bearing create/update must return 5xx when the PG association transaction fails, and must not return success; body/title saves, `UpsertNote`, `UpsertNoteFromFile` and `reindex` must never change `note_tags`; a stale-revision upsert must not clear links.
2. **Note row with live links** (Task 3): deleting a `notes` row that still has `note_tags` must not silently drop links — reindex keeps the row and reports it; purge deletes links and row in one CAS transaction.
3. **Migration truth and rollback** (Task 4): file `tagIds` wins; unknown/foreign/deleted IDs are ignored and counted; DB-only links are dropped and listed; missing note files lose links and are listed; non-empty target refused; any structural mismatch rolls back the whole PG transaction and leaves files/old DB untouched.
4. **Restore atomicity** (Tasks 2, 5): revoke happens in the restore transaction; restore failure leaves the old DB and note tree intact; crash after DB commit and before directory swap is completed on next start; old-format and newer-schema snapshots are refused.
5. **`note.md` compatibility** (Tasks 3, 4): legacy files with `tagIds` still parse and save without error and drop the key on save; no code path writes `tagIds` again; API omission/`[]`/`null` semantics stay identical.

## File Structure

- `internal/testpg/testpg.go` — per-test schema DSN + `Open` helper (tests only).
- `scripts/dev-pg.sh` — local PG17 container for development/tests.
- `internal/store/*.go` — PostgreSQL store: `store.go` (open/migrate/types), `notes.go`, `tags.go`, `maintenance.go`, `render_columns.go`, `users.go`, `sessions.go`, `account.go`, `admin.go`, `api_tokens.go`, `share_links.go`, `tag_shares.go`, `settings.go`.
- `internal/config/config.go` — DSN flag/env, pool size, PG tool paths.
- `internal/note/note.go`, `internal/note/legacy.go` — front matter without `tagIds`; legacy read/strip helpers for migration.
- `internal/reindex/reindex.go` — file-driven index only, keeps tagged orphans.
- `internal/httpapi/notes.go`, `tags.go`, `tag_exposure.go`, `tag_collection.go`, `ui.go` — tags read/written via store.
- `internal/migrate/migrate.go`, `sqlite.go`, `testdata/schema_v7.sql` — one-shot import command.
- `internal/backup/backup.go`, `restore.go`, `restorelog.go`, `archive.go` — snapshot v2, single-transaction restore + revoke, crash recovery.
- `cmd/notebook/main.go` — command wiring, lock/recovery, `migrate-sqlite`.
- `deploy/notebook.service`, `deploy/notebook-backup.service`, `deploy/README.md`, `README.md`.
- Test files next to each package; all DB tests use `internal/testpg`.

---

### Task 1: Test PostgreSQL harness

**Files:**
- Create: `internal/testpg/testpg.go`, `internal/testpg/testpg_test.go`, `scripts/dev-pg.sh`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Consumes: `NOTEBOOK_TEST_DATABASE_URL` (e.g. `postgres://notebook:notebook@127.0.0.1:55432/notebook_test?sslmode=disable`).
- Produces:
  - `func DSN(t testing.TB) string` — creates a fresh schema `test_<random>`, returns the env DSN with `search_path=<schema>`, registers cleanup that drops the schema `CASCADE`.
  - (Task 2 adds `func Open(t testing.TB) *store.DB`.)

- [ ] **Step 1: Write the failing test.** `internal/testpg/testpg_test.go`: call `DSN(t)` twice, assert the two strings differ, open each with `database/sql` + `pgx` driver, `SELECT current_schema()`, assert each equals its own schema name; after `t.Cleanup` (run manually via a subtest or check information_schema) verify the schema is gone. Add a subtest asserting the helper fails loudly when the env var is empty (invoke a helper that returns an error rather than `t.Fatal`, then assert the error text mentions `NOTEBOOK_TEST_DATABASE_URL`).
- [ ] **Step 2: Run it and confirm it fails** with `go test ./internal/testpg/` (package does not exist yet / env missing).
- [ ] **Step 3: Implement.** `go get github.com/jackc/pgx/v5/stdlib@latest`. In `testpg.go`: read env, error text must say how to start `scripts/dev-pg.sh`; connect to the env DSN with `pgx/v5/stdlib` (`sql.Open("pgx", env)`), `CREATE SCHEMA test_<16 hex>`; build DSN: for URL form parse with `net/url`, set query param `search_path=<schema>`; for keyword form append ` search_path=<schema>`; cleanup opens a fresh admin connection, `DROP SCHEMA <schema> CASCADE`. `testpg_test.go` uses only `DSN` (no store dependency).
- [ ] **Step 4: Write `scripts/dev-pg.sh`** (`start|stop|reset`): `docker run --name notebook-pg-dev -e POSTGRES_USER=notebook -e POSTGRES_PASSWORD=notebook -e POSTGRES_DB=notebook_test -p 127.0.0.1:55432:5432 -v notebook-pg-dev-data:/var/lib/postgresql/data postgres:17`; `reset` removes the volume and recreates. Print the test URL on `start`.
- [ ] **Step 5: Run** `scripts/dev-pg.sh start`, then `NOTEBOOK_TEST_DATABASE_URL=postgres://notebook:notebook@127.0.0.1:55432/notebook_test?sslmode=disable go test ./internal/testpg/`; expect pass.
- [ ] **Step 6: Commit** `git add go.mod go.sum internal/testpg scripts/dev-pg.sh && git commit -m "test: add PostgreSQL test schema harness"`.

---

### Task 2: Port store, config, runtime commands and snapshots to PostgreSQL

**Files:**
- Modify: `internal/store/store.go`, `notes.go`, `tags.go`, `maintenance.go`, `render_columns.go`, `users.go`, `sessions.go`, `account.go`, `admin.go`, `api_tokens.go`, `share_links.go`, `tag_shares.go`, `settings.go`, all `internal/store/*_test.go`
- Modify: `internal/testpg/testpg.go` (add `Open`)
- Modify: `internal/config/config.go`, `internal/config/config_test.go`
- Modify: `cmd/notebook/main.go`, `cmd/notebook/main_test.go`
- Modify: `internal/backup/backup.go`, `restore.go`, `archive.go`, `backup_test.go`
- Modify: `internal/httpapi/helpers_test.go`, `note_response_internal_test.go`, `tag_exposure_test.go` (DSN override), `internal/reindex/reindex_test.go`, `internal/render/worker_test.go` — only the `store.Open(...)`/test-DSN plumbing in this task
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces (store):
  - `type Options struct { MaxOpenConns int }`; `func Open(dsn string) (*DB, error)`; `func OpenWithOptions(dsn string, opt Options) (*DB, error)` (default max open/idle 10).
  - `const SchemaVersion = 1`; `func (db *DB) ServerMajorVersion(ctx context.Context) (int, error)` (`current_setting('server_version_num')::int / 10000`).
  - Removed: `OpenReadOnly`, `VacuumInto`, `formatTime`, `formatNullableTime`, `parseTime`, `boolToInt`, SQLite DSN helpers.
  - `Migrate()`: one transaction; `pg_advisory_xact_lock(736692620300)`; `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`; read `COALESCE(MAX(version),0)`; error if `> SchemaVersion`; execute each pending `migrations[i]` and `INSERT INTO schema_migrations(version) VALUES (v)`; commit.
  - `isUniqueViolation` checks `errors.As(err, &pgErr)` with `pgconn.PgError.Code == "23505"`.
- Produces (config):
  - `Config{Addr, DataDir, ChromiumPath, DatabaseURL string; DBMaxConns int; PGDumpPath, PGRestorePath, PSQLPath string}`.
  - `Load(args)` registers `-db` (default `NOTEBOOK_DATABASE_URL`), `-db-max-conns` (default 10); missing DSN returns `errors.New("database URL required: pass -db or set NOTEBOOK_DATABASE_URL")`; tool paths from `NOTEBOOK_PG_DUMP`/`NOTEBOOK_PG_RESTORE`/`NOTEBOOK_PSQL` (defaults `pg_dump`, `pg_restore`, `psql`).
  - `func AddDBFlag(fs *flag.FlagSet) *string` registers `-db` with env default; `func ToolPaths() (dump, restore, psql string)`.
- Produces (testpg): `func Open(t testing.TB) *store.DB` — `store.Open(DSN(t))` + `Migrate` + cleanup close.
- Produces (backup): manifest `FormatVersion = 2`, `SchemaVersion`; members `notebook.dump`, `notes.tar.zst`, `manifest.json`; `Create` validates tool major version against server; restore applies dump + revoke via `psql --single-transaction`; rejects `FormatVersion != 2` ("old snapshot format; restore with the previous notebook binary") and `SchemaVersion > store.SchemaVersion`; runs `db.Migrate()` after restore.

**PG schema v1 (all tables in one migration; indexes keep existing names):**
- `users(id TEXT PK, username TEXT NOT NULL UNIQUE, pass_hash TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user','admin')), disabled BOOLEAN NOT NULL DEFAULT false, created_at TIMESTAMPTZ NOT NULL, last_login_at TIMESTAMPTZ)`
- `sessions(id TEXT PK, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, created_at TIMESTAMPTZ NOT NULL, expires_at TIMESTAMPTZ NOT NULL, ua TEXT NOT NULL DEFAULT '')`; indexes `idx_sessions_user(user_id)`, `idx_sessions_expires(expires_at)`
- `audit_log(id TEXT PK, actor_id TEXT NOT NULL, action TEXT NOT NULL, target_id TEXT NOT NULL, at TIMESTAMPTZ NOT NULL)`; `idx_audit_at(at DESC)`
- `notes(id TEXT PK, user_id TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ NOT NULL, updated_at TIMESTAMPTZ NOT NULL, revision INTEGER NOT NULL DEFAULT 0, body_text TEXT NOT NULL DEFAULT '', rendered_revision INTEGER, render_status TEXT NOT NULL DEFAULT 'queued' CHECK (render_status IN ('queued','rendering','ready','failed')), render_error TEXT, render_started_at TIMESTAMPTZ, deleted_at TIMESTAMPTZ, size_bytes BIGINT NOT NULL DEFAULT 0, has_mermaid BOOLEAN NOT NULL DEFAULT false, UNIQUE (id, user_id))`; `idx_notes_user_updated(user_id, updated_at DESC)`, `idx_notes_render(render_status, updated_at)`
- `api_tokens(id TEXT PK, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, prefix TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL, last_used_at TIMESTAMPTZ, revoked_at TIMESTAMPTZ)`; `idx_api_tokens_user(user_id)`
- `share_links(id TEXT PK, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, note_id TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, created_at TIMESTAMPTZ NOT NULL, expires_at TIMESTAMPTZ NOT NULL, revoked_at TIMESTAMPTZ)`; `idx_share_links_note(user_id, note_id)`, `idx_share_links_expires(expires_at)`
- `tags(id TEXT PK, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, name TEXT NOT NULL, name_key TEXT NOT NULL, UNIQUE (user_id, name_key), UNIQUE (id, user_id))`
- `note_tags(user_id TEXT NOT NULL, note_id TEXT NOT NULL, tag_id TEXT NOT NULL, PRIMARY KEY (user_id, tag_id, note_id), FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE, FOREIGN KEY (note_id, user_id) REFERENCES notes(id, user_id) ON DELETE RESTRICT)`; `idx_note_tags_note(note_id)`
- `tag_share_links(id TEXT PK, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, tag_id TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, created_at TIMESTAMPTZ NOT NULL, expires_at TIMESTAMPTZ, revoked_at TIMESTAMPTZ, FOREIGN KEY (tag_id, user_id) REFERENCES tags(id, user_id) ON DELETE CASCADE)`; `idx_tag_share_links_tag(user_id, tag_id)`, `idx_tag_share_links_expires(expires_at)`
- `settings(key TEXT PK, value TEXT NOT NULL)`

**Query conversion rules:** every `?` → `$N`; pass/scan `time.Time`, `sql.NullTime`, `bool` directly; remove text timestamp formatting; `INSERT OR IGNORE` → `ON CONFLICT DO NOTHING`; tag search keeps `name_key LIKE $2 ESCAPE '\'` with the existing `escapeLike`; keep chunked `IN` lists but bind a `text[]` parameter (`= ANY($2)`) where a chunk is only a parameter-limit workaround; `rows.Close()` before the second query is no longer required (keep it anyway where it already exists).

**Behavior in this task stays as today:** `UpsertNote`/`UpsertNoteFromFile` still replace `note_tags` from `n.TagIDs`; `DeleteNoteRow` still deletes links then row; httpapi still reads tags from the file. Task 3 changes those.

- [ ] **Step 1: Write failing store tests** (package `store_test`, using `testpg.Open` after Step 2's helper; initially `store.Open(dsn)` treats the DSN as a SQLite path so they fail):
  - fresh DB has `schema_migrations` version 1 and all 10 tables;
  - `Migrate()` twice is a no-op; two goroutines calling `Migrate()` on a fresh schema both succeed;
  - `CreateTag` duplicate folded name returns `ErrDuplicate`; `GetTag` foreign ID returns `ErrNotFound`;
  - boolean and timestamp round-trip: `SetUserDisabled`, `CreateSession`/`SessionInfo` expiry compare, note `HasMermaid`/`DeletedAt`/`CreatedAt` preserved (UTC);
  - `note_tags` FKs: deleting a `tags` row cascades links and tag shares; direct `DELETE FROM notes` with links fails with FK error; deleting the links first allows the delete;
  - search with `%`/`_` in `q` matches literally (existing test kept, adapted).
- [ ] **Step 2: Add `testpg.Open`**, then run `go test ./internal/store/...` and confirm failure (SQLite driver cannot open the PG DSN).
- [ ] **Step 3: Implement store.go** — pgx import, `Open`/`OpenWithOptions` with pool settings, schema v1 migration list, `Migrate`, `isUniqueViolation`, `SchemaVersion`, `ServerMajorVersion`; delete SQLite DSN/PRAGMA/`OpenReadOnly`/`VacuumInto` code and time/bool helpers. Run store tests; fix compile errors across all store files as you convert them.
- [ ] **Step 4: Convert every store method file** to `$N` and native types (order: `users.go`, `sessions.go`, `account.go`, `admin.go`, `api_tokens.go`, `share_links.go`, `settings.go`, `tags.go`, `notes.go`, `render_columns.go`, `maintenance.go`, `tag_shares.go`). Run `go test ./internal/store/...` until green.
- [ ] **Step 5: Convert test plumbing repo-wide.** Replace `store.Open(filepath.Join(dir,"notebook.db"))` + `Migrate` with `testpg.Open(t)` in `internal/httpapi/helpers_test.go:41`, `internal/httpapi/note_response_internal_test.go:19`, `internal/httpapi/tag_exposure_test.go:513` (the direct SQLite DSN override — replace with a testpg schema DSN and adjust the `?` placeholder in the SQL), `internal/reindex/reindex_test.go:29`, `internal/render/worker_test.go:83`, `internal/backup/backup_test.go:32`, `cmd/notebook/main_test.go:328,365`. Rewrite `internal/store/users_test.go` file-path tests (lines 324-438: concurrent open, `:memory:`, relative path, data-dir creation) into PG-appropriate tests (separate schemas are isolated; `Open` with an unreachable DSN fails) or delete the SQLite-only ones. Run `go test ./internal/httpapi/... ./internal/reindex/... ./internal/render/...` with the env set.
- [ ] **Step 6: Config.** Write failing `config_test.go` cases: `-db` beats env; env used when flag absent; neither → error text; `-db-max-conns` parsed; `ToolPaths` reads env with defaults. Implement `config.go` per Interfaces. Run `go test ./internal/config/`.
- [ ] **Step 7: main wiring.** `serve` opens `store.OpenWithOptions(cfg.DatabaseURL, store.Options{MaxOpenConns: cfg.DBMaxConns})`; `openStore(ctx, cfg)` becomes `openStore(cfg)` using DSN; `reindexCmd` drops the SQLite `OpenReadOnly` branch and always opens the store (`-dry-run` still writes nothing); `backupCmd`/`restoreCmd`/`purgeCmd` parse `-db` via `config.AddDBFlag`, fill tool paths with `config.ToolPaths()`, and pass the full `config.Config` to `backup.*`; `renderCmd` uses `openStore(cfg)`. Update `usage()` to mention `-db`/`NOTEBOOK_DATABASE_URL` and `migrate-sqlite` (command added in Task 4). Update `cmd/notebook/main_test.go` expectations (no `notebook.db`; snapshot member `notebook.dump`; backup needs `-db`).
- [ ] **Step 8: Backup v2.** Write failing tests in `backup_test.go` using `testpg`: `Create` writes `notebook.dump`, `notes.tar.zst`, `manifest.json` with `formatVersion:2` and `schemaVersion:1`, counts correct, all tables present in dump (restore and count); restore into the same schema after mutating data restores users/notes/tags/links/settings, revokes `tag_share_links` (all rows `revoked_at IS NOT NULL`) but keeps `share_links` unrevoked; old-format manifest (no `formatVersion`, member `notebook.db`) is rejected with the old-binary message; manifest with `schemaVersion: 2` is rejected; missing `pg_dump`/`pg_restore`/`psql` binary gives a clear error; tool major version mismatch (use a fake script printing `pg_dump (PostgreSQL) 16.0`) is rejected. Implement:
  - `pgEnv(dsn)` via `pgx.ParseConfig`: set `PGHOST/PGPORT/PGUSER/PGPASSWORD/PGDATABASE` and `PGOPTIONS=-c search_path=<RuntimeParams["search_path"]>` when present; never pass the DSN in argv.
  - `checkToolVersion(ctx, bin, serverMajor)` parses `--version`.
  - `Create`: check DataDir and dump tools; open store, `Migrate`, `CountNoteRows`, run `pg_dump --format=custom --no-owner --no-privileges --file=<tmp>/notebook.dump`, write notes archive, hashes, manifest, atomic rename, prune (unchanged).
  - `RestoreWithOptions`: manifest checks first; acquire data lock; extract notes into sibling stage and verify member hashes; `pg_restore --clean --if-exists --no-owner --no-privileges --file=<tmp>/restore.sql <dump>`; append `UPDATE tag_share_links SET revoked_at = now() WHERE revoked_at IS NULL;`; run `psql --single-transaction --set ON_ERROR_STOP=1 --file=<tmp>/restore.sql`; open store on restored DB, `Migrate`, close; swap dirs (existing backup dir naming); on any error remove stage and leave data dir untouched.
  - `Purge`: open store with `cfg.DatabaseURL`, `Migrate`, `AllNotes`, `DeleteNoteRowIfDeleted`, remove dirs.
  - `archive.go` unchanged except unused imports.
- [ ] **Step 9: Run** `NOTEBOOK_TEST_DATABASE_URL=... go test ./...`; fix regressions. Also run `go vet ./...`.
- [ ] **Step 10: Commit** `git add -A && git commit -m "feat: move store, runtime and snapshots to PostgreSQL"`.

---

### Task 3: `note_tags` becomes the authority; `note.md` drops `tagIds`

**Files:**
- Modify: `internal/note/note.go`, `internal/note/note_test.go`
- Create: `internal/note/legacy.go`, `internal/note/legacy_test.go`
- Modify: `internal/store/notes.go`, `tags.go`, `maintenance.go`, store tests
- Modify: `internal/httpapi/notes.go`, `tags.go`, `tag_exposure.go`, `tag_collection.go`, `ui.go` and their tests
- Modify: `internal/reindex/reindex.go`, `reindex_test.go`
- Modify: `cmd/notebook/main.go` (reindex output), `cmd/notebook/main_test.go`
- Modify: `internal/render/artifact_source_test.go` (remove `Front.TagIDs` use)
- Modify: `internal/httpapi/tag_exposure_test.go`, `tags_test.go`, `tag_shares_test.go`, `tag_collection_test.go`, `note_response_test.go`, `note_response_internal_test.go`, `ui_test.go`

**Interfaces:**
- Produces (note):
  - `Front` no longer has `TagIDs`; `Encode` never emits `tagIds`; `Parse` ignores a `tagIds` key (yaml default).
  - `func LegacyTagIDs(b []byte) (ids []string, present bool, err error)` — reads the old `tagIds` key from the front-matter block with the old rules (missing/null → present false; non-sequence or non-string element → `ErrInvalidFrontMatter`).
  - `func StripLegacyTagIDs(path string) (bool, error)` — if `tagIds` is present, `Read` + `WriteAtomic` the file (revision, title, body unchanged) and return true; otherwise false.
- Produces (store):
  - `var ErrNoteHasTags = errors.New("store: note still has tag links")`.
  - `func (db *DB) ReplaceNoteTags(ctx, userID, noteID string, tagIDs []string) error` — dedupe/sort; delete links not in the set; insert only IDs owned by `userID`; unknown/foreign IDs ignored.
  - `func (db *DB) UpsertNoteWithTags(ctx, n Note, tagIDs []string) error` — one transaction: upsert the notes row with the existing revision guard (`ErrStaleIndex` rolls back links too) + replace the link set with `tagIDs`.
  - `func (db *DB) NoteTagIDs(ctx, userID, noteID string) ([]string, error)` — sorted; empty slice when none.
  - `func (db *DB) NoteHasTag(ctx, userID, noteID, tagID string) (bool, error)`.
  - `UpsertNote` and `UpsertNoteFromFile` ignore `n.TagIDs` and never touch `note_tags`.
  - `DeleteNoteRow`: if the note has links return `(false, ErrNoteHasTags)` without deleting; else delete the row.
  - `DeleteNoteRowIfDeleted`: one transaction; `DELETE FROM note_tags nt USING notes n WHERE nt.note_id = n.id AND n.id = $1 AND n.deleted_at = $2`; then `DELETE FROM notes WHERE id = $1 AND deleted_at = $2`; return whether the note row was deleted.
  - `NoteByID`, `AllNotes`, list queries still populate `TagIDs` from `note_tags`.
- Produces (reindex): `Stats.KeptTagged int`; file tags are never read; unseen rows with `ErrNoteHasTags` stay and increment `KeptTagged`; in dry-run, unseen rows whose `AllNotes` row has `len(TagIDs) > 0` count as `KeptTagged` instead of `Deleted`. `noteDiffers` drops `TagIDs`.
- Produces (httpapi):
  - `func (s *Server) indexNote(ctx, doc note.Doc, tagIDs []string) error` — `tagIDs == nil` calls `UpsertNote` (leave links); non-nil calls `UpsertNoteWithTags`. Returns the error; callers decide.
  - `func exposureChangeDigest(doc note.Doc, tagIDs []string) string` (sorted copy of the argument).
  - `func (s *Server) confirmTagExposure(w, r, userID, operation, noteID string, revision int, next note.Doc, nextTagIDs, addedTagIDs []string) bool` (digest over `nextTagIDs`).
  - Removed: `liveTagIDs`, `liveTagIDsFrom`, `hasTagID`.

**Behavior:**
- `createNote`: local `tagIDs` (validate returns non-nil empty for `[]`); `confirmTagExposure(..., tagIDs, tagIDs)`; write file; `err := indexNote(ctx, written, tagIDsOrNil)` where `tagIDsOrNil` is `tagIDs` when `req.TagIDs.set` else `nil`; if `req.TagIDs.set && err != nil` → best-effort remove the new note directory and 500; if `!set && err != nil` → log only.
- `updateNote`: `existing, err := s.db.NoteTagIDs(ctx, u.ID, id)` (500 on error); if `req.TagIDs.set` validate into `next` else `next = existing`; `added = next \ existing`; exposure with `nextTagIDs=next, added`; write file; `err := indexNote(ctx, written, next if set else nil)`; if `set && err != nil` → 500 (file keeps new revision, links unchanged because the transaction rolled back).
- `deleteNote`, `handleFork`: `indexNote(ctx, written, nil)` best effort (log on error).
- `handleRestore`: tags from the `NoteByID` row (`row.TagIDs`, empty if the row is missing); exposure with `nextTagIDs=row.TagIDs`; after moving/writing, `indexNote(ctx, written, nil)` (links preserved in trash); response reads from DB.
- `writeNoteResponse`: `s.db.NoteTagIDs` → 500 on error; `writeNoteMutationResponse`: `NoteTagIDs`, fallback to empty on error.
- `ui.go` detail page: `liveIDs, err := s.db.NoteTagIDs(ctx, u.ID, id)` then filter through the names map.
- `tag_collection.go`: `collectionLiveNote` drops the file-tag check; `collectionArtifactNote` uses `NoteHasTag` (error → 500, false → 404); remove `hasTagID` if now unused.
- `reindex`: no `ListTags`/`effectiveTagIDs`; `n.TagIDs` never set on the store row; unseen rows per Produces; `main.go` prints `kept-tagged=%d` after `misplaced=%d`.

- [ ] **Step 1: Write failing tests.**
  - `note_test.go`: a file with `tagIds: [a, b]` parses; `Encode` output has no `tagIds`; `Parse` of a file with invalid `tagIds: 5` still succeeds; `StripLegacyTagIDs` removes the key, keeps revision/body/title, returns true once then false; `LegacyTagIDs` returns ids/present and errors on a non-sequence.
  - store tests: `UpsertNote` does not change links; `UpsertNoteWithTags` sets links atomically and a stale revision returns `ErrStaleIndex` without changing links; `ReplaceNoteTags` ignores unknown/foreign IDs, clears with `[]`, dedupes/sorts; `DeleteNoteRow` on a tagged note returns `ErrNoteHasTags` and leaves row+links; `DeleteNoteRowIfDeleted` with a mismatched `deletedAt` leaves links, with a match deletes links+row; deleting the tag removes links and tag shares.
  - httpapi tests: create with tags → file has no `tagIds`, API returns tags, DB has links; body-only save keeps links; title save keeps links; update omitted keeps, `[]` clears, `null` 400, unknown/foreign ID 400; tag change bumps revision; tag change with a failing DB returns 500 and does not report success (use a closed store or a store wrapper that errors — e.g. close `s.db` after file write via a test hook, or call handler with `db` closed after seeding); delete tag → note JSON tagIds empty, collection link 404; rename tag keeps links; delete note (trash) keeps links, restore brings them back, purge deletes links+row; fork has no links; exposure confirmation still required and digest binds the new tag set; collection artifact and live pages resolve by DB links; UI detail shows tags.
  - reindex tests: file tags ignored; orphan tagged row kept and `KeptTagged` increments; untagged orphan deleted; `UpsertNoteFromFile` leaves links untouched; dry-run reports `KeptTagged`.
  - Remove all `doc.Front.TagIDs` reads/writes from tests; use API responses or `db.NoteTagIDs`.
- [ ] **Step 2: Run the new tests** (with env) and confirm they fail for the expected reasons (compile errors for `Front.TagIDs` in tests come after implementation; run the store tests first).
- [ ] **Step 3: Implement note package** (`note.go` removals, `legacy.go`), run `go test ./internal/note/`.
- [ ] **Step 4: Implement store changes** (`notes.go`, `tags.go`, `maintenance.go`), run `go test ./internal/store/`.
- [ ] **Step 5: Implement httpapi, reindex, ui, collection, exposure** changes and update `cmd/notebook/main.go` output; run `go test ./internal/httpapi/... ./internal/reindex/... ./internal/render/... ./cmd/notebook/...`.
- [ ] **Step 6: Run full** `NOTEBOOK_TEST_DATABASE_URL=... go test ./...`; `go vet ./...`.
- [ ] **Step 7: Commit** `git add -A && git commit -m "feat: make note_tags authoritative and drop tagIds from note.md"`.

---

### Task 4: `notebook migrate-sqlite`

**Files:**
- Create: `internal/migrate/migrate.go`, `internal/migrate/sqlite.go`, `internal/migrate/testdata/schema_v7.sql`, `internal/migrate/migrate_test.go`
- Modify: `cmd/notebook/main.go`, `cmd/notebook/main_test.go`

**Interfaces:**
- Consumes: `config.Config` (`DataDir`, `DatabaseURL`), `note.Read`, `note.LegacyTagIDs`, `note.StripLegacyTagIDs`, `store.Open`, `store.Migrate`, `modernc.org/sqlite`.
- Produces:
  - `type Summary struct { Tables map[string]int; Associations int; IgnoredUnknown int; IgnoredForeign int; DroppedDBOnly []Link; FileOnly int; MissingNoteFiles []string; StrippedFiles int; ArchivedDB string }`; `type Link struct { UserID, NoteID, TagID string }`.
  - `func Run(ctx context.Context, cfg config.Config) (Summary, error)` — assumes the caller holds the data-dir lock.
  - `notebook migrate-sqlite [-data DIR] -db DSN` command.

**Behavior:**
- Open `<dataDir>/notebook.db` read-only (`modernc.org/sqlite`); `PRAGMA user_version` must be 7, else error telling the operator to start the old binary once; read all 10 tables into memory (including `settings`), converting RFC3339 text → `time.Time` and 0/1 → bool.
- Open PG with `cfg.DatabaseURL`, `Migrate`, and require all 10 tables empty (`SELECT count(*)`) and `schema_migrations` max version == `store.SchemaVersion`; otherwise refuse (`target database is not empty`).
- Walk `notes/` and `trash/` for `note.md`; for each file: `note.Read` (parse error → structural error), `note.LegacyTagIDs` (error → structural error), owner from front matter; require an old `notes` row for the file's id (else structural error listing it); compute associations = file ids filtered to tags in the old `tags` table owned by the file owner, deduped/sorted; classify ignored IDs as foreign (tag exists under another user) or unknown (no tag row, including deleted tags). Old `note_tags` rows not in the computed set → `DroppedDBOnly` list; computed IDs not in the old set → `FileOnly++`. Notes rows with no file: no associations; if they had old links, list in `MissingNoteFiles`.
- In one PG transaction: insert all rows of `users, sessions, api_tokens, audit_log, notes, tags, note_tags (computed), tag_share_links, share_links, settings`; verify row counts and key sets (users IDs, notes ID set, tags (id,name,user_id), share/tag-share counts and token hashes, sessions/api_tokens/audit_log/settings counts, note_tags == computed) — any mismatch rolls back with an error.
- After commit: strip `tagIds` from every `note.md` under `notes/` and `trash/` via `note.StripLegacyTagIDs`, count rewrites; rename old DB to `notebook.db.migrated-<UTC 20060102T150405Z>` and remove `-wal`/`-shm` if present; collect strip errors and return them with the summary (DB migration stays committed; leftover keys are ignored by the new binary).
- Command: parse `-data` and `-db` (`config.AddDBFlag`), require DSN, acquire `datalock.Acquire(dataDir)`, call `migrate.Run`, print a summary (table counts, associations, ignored counts, dropped links, missing files, stripped files, archive name). Add to `usage()` and dispatch.
- `internal/migrate/testdata/schema_v7.sql`: a copy of the SQLite v1–v7 DDL (tables + indexes) used to create fixtures.

- [ ] **Step 1: Write failing tests** in `migrate_test.go` using `testpg`:
  - build a v7 SQLite fixture from `testdata/schema_v7.sql`, seed users, notes rows, tags (owned/foreign), old `note_tags`, `share_links`, `tag_share_links`, `settings`; write note files (one with known tags, one with unknown/foreign IDs, one in `trash/`, one with tags whose notes row exists but file missing, one with old-only link); run `Run`; assert every PG table matches source (converted types), associations equal the file-derived set, summary counts/lists, files stripped (revision/title/body unchanged), old DB renamed and still readable, second run refuses non-empty target;
  - non-empty target (pre-seed one row) → error and no files stripped/DB untouched;
  - invalid `tagIds` in a file → error, PG empty, files untouched, old DB not renamed;
  - file with `tagIds` but no old `notes` row → error, rollback;
  - old SQLite `user_version != 7` → error.
- [ ] **Step 2: Run** `go test ./internal/migrate/` and confirm failure.
- [ ] **Step 3: Implement** `sqlite.go` (read old DB), `migrate.go` (compute, insert, verify, strip, archive), main command wiring; run tests until green.
- [ ] **Step 4: Run** `go test ./cmd/notebook/...` and full suite.
- [ ] **Step 5: Commit** `git add -A && git commit -m "feat: add migrate-sqlite command"`.

---

### Task 5: Restore log and crash recovery

**Files:**
- Create: `internal/backup/restorelog.go`
- Modify: `internal/backup/restore.go`, `backup_test.go`
- Modify: `cmd/notebook/main.go`, `cmd/notebook/main_test.go`

**Interfaces:**
- Produces (backup):
  - `func PendingRestore(dataDir string) (bool, error)` — checks `<dataDir>.restore.json`.
  - `func RecoverPending(ctx context.Context, cfg config.Config) error` — idempotent; completes or redoes a pending restore, removes the log.
  - `var restorePhaseHook func(phase string) error` — test-only hook (nil in production) called at `db_restoring`, `db_ready`, `dir_swapped`.
  - Log struct (JSON): `{Phase, DataDir, Snapshot, StageDir, BackupDir}`; phases `db_restoring`, `db_ready`.
- Behavior:
  - `RestoreWithOptions`: after staging/verifying notes, write log `db_restoring`; run DB restore + revoke + `Migrate`; on error remove log and stage (DB rolled back) and return; write log `db_ready`; swap dirs (rename data dir → backup dir, stage → data dir); remove log. Hook calls after each phase.
  - `RecoverPending`: read log; `db_restoring` → re-run DB restore + revoke + `Migrate` from the recorded snapshot, write `db_ready`; `db_ready` → if stage exists swap dirs, else if data dir exists assume swap done; remove log. Lock the directory being operated on (`dataDir` if it exists else `StageDir`) for the duration.
  - main: helper `ensureNoPendingRestore(ctx, cfg)` called at the start of `serve`, `openStore` callers, and `backup`/`restore`/`purge` before acquiring/using the data lock: if `PendingRestore(dataDir)` → `RecoverPending`, then re-acquire the data-dir lock; `serve` loops lock → if pending, release → recover → lock again.
  - Tests: simulate failure before DB commit (hook returns error at `db_restoring` → restore returns error, DB unchanged, old dir intact, no log/stage); simulate crash after DB commit (hook returns sentinel at `db_ready`; DB restored+revoked, old dir still in place; `RecoverPending` swaps dirs and removes log); simulate crash after dir rename before stage rename (construct state manually: data dir missing, backup dir present, stage present, log `db_ready`; `RecoverPending` completes); stale log with stage missing and data dir present → log removed; verify restore SQL file contains the revoke UPDATE and `psql` is invoked with `--single-transaction` (unit-test the script builder).
- [ ] **Step 1: Write failing tests** in `backup_test.go` (with `testpg` + real `pg_dump`/`pg_restore`/`psql`).
- [ ] **Step 2: Run and confirm failure.**
- [ ] **Step 3: Implement** `restorelog.go`, refactor `restore.go` to use it, wire `main.go`; run tests.
- [ ] **Step 4: Run full** suite + `go vet ./...`.
- [ ] **Step 5: Commit** `git add -A && git commit -m "feat: recover interrupted restores on startup"`.

---

### Task 6: Deployment and documentation

**Files:**
- Modify: `deploy/notebook.service`, `deploy/notebook-backup.service`, `deploy/README.md`, `README.md`

**Steps:**
- [ ] **Step 1:** Add `EnvironmentFile=/home/ubuntu/.config/notebook/env` to both units (0600 file with `NOTEBOOK_DATABASE_URL=postgres://notebook:PASSWORD@127.0.0.1:5432/notebook?sslmode=disable`, owned by ubuntu, outside the data dir because restore replaces it).
- [ ] **Step 2:** `deploy/README.md`: create role/db SQL (`CREATE ROLE notebook LOGIN PASSWORD '...'; CREATE DATABASE notebook OWNER notebook;` — no `CREATEDB`), env file setup, install PG17 client tools as root (`pg_dump`, `pg_restore`, `psql`), `NOTEBOOK_PG_DUMP`/`NOTEBOOK_PG_RESTORE`/`NOTEBOOK_PSQL` overrides, migration runbook (stop service → full backup → `notebook migrate-sqlite -data ... -db ...` → start new binary → verify tags/filters/collection links/saves/restores → keep old binary and pre-migration snapshot for rollback), restore log behavior, backup format change, "只备份笔记目录不再足够".
- [ ] **Step 3:** `README.md`: quick start with PG (`scripts/dev-pg.sh`, `-db`/`NOTEBOOK_DATABASE_URL`), data directory (no `notebook.db` at runtime), CLI (`migrate-sqlite`, `-db`, tool env vars), testing (`NOTEBOOK_TEST_DATABASE_URL`, each test schema, env missing fails), backup/restore (v2 format, pg tools, restore log, schema-version compatibility), known boundaries (single instance, old snapshots need old binary).
- [ ] **Step 4:** Verify docs mention the 10-table reality (`settings`) and the `psql` requirement; check unit files with `grep -n EnvironmentFile deploy/*.service`.
- [ ] **Step 5: Commit** `git add deploy README.md && git commit -m "docs: document PostgreSQL deployment and migration"`.

---

### Task 7: Final verification sweep

**Steps:**
- [ ] **Step 1:** `gofmt -l .` is empty; `go vet ./...` passes.
- [ ] **Step 2:** `NOTEBOOK_TEST_DATABASE_URL=... go test ./...` passes with `scripts/dev-pg.sh` running.
- [ ] **Step 3:** `grep -rn "modernc.org/sqlite" --include='*.go' .` shows only `internal/migrate` (and its tests); `grep -rn "notebook.db" --include='*.go' .` shows only migrate/backup-old-format references and tests.
- [ ] **Step 4:** Confirm no `?` placeholders remain in `internal/store` SQL (`grep -rn 'VALUES (?' internal/store` empty).
- [ ] **Step 5:** Review `git diff` against the spec's 反目标 list (no SQLite on serve/reindex/backup/restore; no tag clears on body save; no `tagIds` written; old links revoked on restore).
- [ ] **Step 6: Commit** any fixes with `git commit -m "chore: final PostgreSQL migration verification"`.

---

## Self-review notes

- Spec coverage: connection/config (Task 2), schema/types (Task 2), tag semantics (Task 3), migration command (Task 4), backups/restore/log/recovery (Tasks 2, 5), deployment/docs (Task 6), tests/dev PG (Tasks 1–5).
- `settings` (10th table) is included everywhere the spec says "9 张表".
- Review Focus items map to tests in Tasks 2–5 as listed.
