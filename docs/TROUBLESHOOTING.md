# Troubleshooting

Symptoms and fixes for pairing, auth, sync and app-state problems. For container-specific checks (`docker compose ps`, health endpoints, logs) see [DOCKER.md](DOCKER.md).

### MCP container health

The container healthcheck uses a Bash TCP connect every 120 seconds (every
5 seconds during the 15-second startup period). Two consecutive failures mark it unhealthy within about four minutes. It sends no HTTP request and
cannot produce `/mcp` 401 log lines; investigate clients or separate HTTP
probes if those persist. `healthy` confirms TCP availability and configured Unix socket existence: run
`scripts/smoke.sh` for authenticated MCP initialization and use `--mcp-socket`
when checking the optional Unix listener. If `WHATSAPP_MCP_SOCKET` is set,
the healthcheck also requires that path to be a Unix socket; removing it
fails the check even if TCP is still open. A wedged event loop with an open
port/socket still reads healthy: this is the accepted trade-off for a light
probe. Each check spawns one Bash process, so process/slab pressure is reduced,
not eliminated; a 24-hour slab bound has not been measured.

Docker Engine 25+ and BuildKit are required for the startup interval. Older
engines ignore it and wait 120 seconds before their first probe; the legacy
builder (`DOCKER_BUILDKIT=0`) rejects the flag.

### Account connection problems

`/api/health` stays alive and `bridge_status` reports `restriction: {kind, expires_at}`
(`bridge_status(detail=true)` the full `connection_problem`) with `kind`, numeric WhatsApp `code`, `since`, and, for temporary bans,
`temp_ban_reason` and `expires_at`. Metrics expose a gauge per kind and
temporary-ban counters by reason. These diagnostics contain no WebAuthn options.
An unlink can coexist with a restriction: `unlinked_at` records the revocation,
while `kind`, reason and expiry keep reporting the ban or lock. Both gauges can
be active. Cleanup removes the revoked session even while dialing stays blocked.

| Kind | Operator action |
|---|---|
| `unlinked` (401) | Device unlink: the bridge stays up in `pairing_required`, discards the revoked session and starts a fresh QR flow. Scan the new QR to link again. |
| `locked` (403) | Check primary-device account access in official WhatsApp; automatic pairing is blocked. |
| `banned` (406) | Resolve the account restriction through official WhatsApp; automatic pairing is blocked. |
| `temporarily_banned` (402) | Wait until `expires_at`; the bridge suspends all dials and resumes afterward. An unknown duration uses one hour. |
| `client_outdated` (405) | Rebuild with an updated whatsmeow version; a changed build identity automatically clears this restriction at startup. |
| `server_error` (5xx) | Check WhatsApp service availability; normal reconnect backoff continues. |
| `other` | Carries the numeric connect-failure code, including 413/414 (CAT). Normal reconnect backoff continues; generic SDK failures stay in memory and log at INFO. |

The last problem is saved as the owner-only file `store/.connection-problem`.
It survives container restarts. Unlink information in this file prevents startup
from connecting with revoked keys: it removes the device the marker names
and verifies its absence before creating a fresh pairing client. Legacy markers
without an identity remove the single-account session. Cleanup starts after
REST is available, has no short deadline, retries database contention/storage
failures and is cancelled only on shutdown. Health stays responsive during it. It then saves
`session_removed:true` so a session saved by the new pairing survives a restart
before authentication completes. Keep the file
until pairing succeeds; deleting it early removes that protection. If local
session removal fails, REST stays alive in `pairing_required` without dialing.
Fix the store error; cleanup retries automatically. A restart resumes pending
cleanup. After successfully replacing `whatsapp.db`, backup restore strips only
the old unlink fields and keeps any account-restriction marker. An unreadable
marker is kept unchanged, with a warning; restore still finishes, and the bridge
refuses that marker until it is repaired. A marker for another
device never deletes a newly restored session.

To explicitly retry a blocked account after resolving its restriction, an unpaired instance with the private operator
listener can use authenticated `POST /operator/v1/pairing/restart`; a live
paired session refuses this operation. Without that listener, stop the bridge,
remove that single saved state file only if it contains no pending unlink, and
restart. For a mixed restriction and unlink, enable the private listener and
restart pairing there: that action clears the resolved restriction while
preserving the revoked identity and cleanup completion. Keep
the databases and account keys.
Do not clear a temporary ban early. An unreadable/corrupt state stops startup
before any connection or QR. `connection_problem_persistence_failed` in health
reports a write error. Only account restrictions block dials on that error;
the gate retries their write while retaining the restriction in memory.
Transient failures keep normal reconnect backoff. `client_outdated` records
the build version, commit and whatsmeow identity; a different build clears
only that class, preserving account bans, locks and any pending unlink fence.
Temporary bans received during a QR attempt resume pairing through the expiry
gate automatically; they do not require an operator restart after expiry.
Connection-event webhooks are available through
`WEBHOOK_FORWARD_CONNECTION_EVENTS` ([payload and debounce](CONFIGURATION.md#connection-monitoring-contract)).
Temporary-ban reasons 101, 102, 103, 104 and 106 are
WhatsApp's own descriptions of sending behaviour, not the bridge's diagnosis.

## LID migration collisions and phone removals

At startup, the local cache pass moves files from `store/<lid>@lid/` into
the phone chat's directory before the client connects or REST accepts requests.
It uses the recorded migration pair when present, otherwise an unguarded current
LID map entry, so archives migrated before the ledger existed are covered too.
The message row must produce exactly the existing cache filename, and no row
with that ID may remain in the LID chat. Equivalent Brazilian phone spellings
are checked against the archive. The pass does not create ledger records.

`LID media relocation: directories=... moved=... kept_duplicate=... left=...`
reports counts only: candidate LID directories, successful file moves, existing
regular destination files preserved as duplicates, and entries without movable ownership.
Nothing is logged when there are no LID entries. Root listing costs one bounded
directory scan (256 entries per page), including unrelated chat directories;
`os.Root` has no filtered LID-directory listing. No LID directories means no SQL.

A file stays in the LID directory when its row is retained there (including a
same-ID twin), its mapping is guarded without a recorded pair, it has no exact
phone-row match, or the destination name already exists. Orphans, profile photos,
unfinished `.part` files and unknown names stay in place. Symlinked directories
and non-regular files are refused. One WARN reports the total failure count
(`LID media relocation: failures=N, those files stay where they are`); DEBUG
has per-file details. Startup continues. Each rename is independent, existing
destination files are never overwritten, and a later startup resumes interrupted work. Empty source
directories are removed. No manual moves are needed; ordinary download, purge,
retention, quota, usage and inventory then use their existing own-directory rule.
S3 skips this pass: objects are keyed by content hash and their message
references already move with the rows.

Startup moves poll definitions and votes with migrated messages. It also
recovers old LID-keyed poll rows only when the destination archive holds that
poll's message. The phone definition wins a collision; votes use resolved bare
voter identities and the latest vote; an equal-time undecodable archived copy
cannot erase a decoded selection during migration. Live votes retain the
existing last-arrival rule within the same stored second, including reporting
a newer undecodable event. No auxiliary
row creates a conversation. Calls use the resolved
phone chat for new offers; lifecycle updates also find an old LID-keyed offer
after a restart. Old call rows move only when a destination chat already exists.
Dependent recovery probes both Brazilian mobile spellings, reusing the existing
destination chat or poll-message spelling; an exact match wins if both exist.
The Go ninth-digit helper prepares alternates only for dependent-row candidates.
On a collision, call outcomes rank `in_progress` below inferred `missed`, then
observed `rejected` / `answered` / `ended`. The better-known outcome carries its
end time, duration and reason; equal-rank destinations keep their state.
Re-delivered offers reuse a row under the raw or verified twin chat rather
than creating another row under the resolved phone chat.
Canonical and raw call writes precede the optional twin lookup. If that lookup
fails, the canonical offer is still inserted and lifecycle writes still persist;
the failed alias leg gets its own WARN while the normal call INFO remains.
It does not count as a lost row; the next event retries the alias. A temporary
duplicate under an old LID spelling merges at startup.
Label associations retain their source namespace and removal tombstones;
readers take the latest action across permitted twins.
The two-minute nonoriginal-receipt cache moves with a current chat migration
without extending its expiry, and durable send-budget contact keys move too.
Older leftover receipt keys expire normally; leftover send-budget keys still
participate in the existing twin lookup.
Bare vote identities are rewritten only with a matching LID-authored poll-vote
pointer, or when the voter is the peer's own LID user in that person's direct
chat under either LID or phone spelling; explicit `@lid` voters already name their namespace. A pointer
already rewritten to the mapped phone author is additional evidence only when
no phone-namespace pointer for that poll/chat is authored by the bare voter
itself. A legacy pointer with a NULL sender namespace is also evidence under
that exclusion, so recovery finishes before the sender pass in one startup.
Guarded LIDs and known phone users are never rewritten. A bare legacy voter without namespace evidence is left
alone, because undecodable votes need not have a pointer message.
After committing dependent changes, `LID dependent migration complete` reports
counts for `polls`, `poll_votes`, `calls`, `receipt_nonoriginals` and
`send_contacts`: source rows rekeyed or collapsed into an existing destination.
Recovery without a chat move reports these counts instead of `nothing to migrate`.

At startup, `LID chat migration complete` reports `collisions` (legacy LID
messages whose ID already exists in the mapped phone chat) and `merged`
(those collisions that filled missing fields, kept a newer edit or preserved
receipt progress). A newer LID edit carries its text, edit timestamp, original
text and mentions together, leaving media alone; a newer phone edit stays.
Only an unedited, untyped, empty phone stub without a media key adopts the LID
payload. Text, edit provenance, type,
reaction/vote pointers, location, view-once and forwarding flags travel with
the media credentials, presentation, timestamp and retry identity. Existing
typed or nonempty phone rows otherwise retain their content and identity. If
both rows have the same media type and the phone row lacks a media key, it can recover
only the credential group, cache timestamp and retry identity; different media
types never share credentials. When a stub has no
sender, its sender identity, namespace and ownership flag travel with the
adopted payload. The newest recorded disappearing-message setting also
survives the chat merge, including an explicit disabling. The timestamp
travels with the snapshot because it names cached media files. S3 references
follow the matching hash; the startup local-cache pass moves matching files to
the phone directory while preserving retained LID rows and existing files. Collision totals are
logged rather than exposed as a metric: the startup migration has no registry.

`Skipping LID chat ...: mapping changed` means a previously migrated LID now
maps to a different phone JID. The migration skips that chat and continues with
others. Its rows remain readable using the LID chat JID.
Brazilian mobile spellings with or without the ninth digit denote the same
number: they do not trigger this guard, and the recorded pair adopts the
current spelling without changing its original migration timestamp.
The guard also refuses a new LID whose phone number is recorded for a different
LID, including the equivalent Brazilian ninth-digit spelling. This can mean the
number was reassigned to a different account. The warning names only the LID;
its chat and sender rows stay in their original namespace for operator review.
This warning says `phone number recorded for another LID`, distinguishing it
from the original `mapping changed` warning for a changed own binding.
A LID whose own recorded phone still matches its current mapping (including
the ninth-digit spelling) is exempt from that reverse conflict. A changed own
mapping still triggers the original guard, regardless of ledger row order.
For that reverse conflict, review the older LID's binding and the destination
archive before changing any ledger record: a reused number alone is not proof
that the two accounts belong in one archived conversation.
The guard cannot verify migrations performed by older releases: records are
created only when this code migrates a LID chat. Earlier migrated pairs have
no record and are not protected; the first migration after upgrade records
the mapping available at that time. The table is not seeded from old data.
Startup also preserves that LID's sender identity in every chat, including
groups, and excludes it from phone-number rewrites. Unknown namespaces can
still be classified as `lid`; only phone-identity classification is guarded.
If only sender rows remain, `Skipping LID sender ...: mapping changed` reports
the same guard. Startup emits one warning per affected LID, including those
seen only as group senders; WARN includes the LID, never the phone numbers.
Pending chat keys use the same guard, and pending sender/recipient identities
are carried unchanged. Check the contact's number change and the session's mapping
before deciding whether archive rows should be reassigned. The warning repeats
once per startup per guarded chat.
If the operator confirms the new mapping is correct and wants the retained
archive reassigned, stop the bridge and take a backup of the store first.
Using SQLite on that instance's `messages.db`, remove only the confirmed pair's
guard record, for example:

```sql
DELETE FROM lid_chat_migrations WHERE lid_jid = '111@lid';
```

Restart the bridge: the next startup merges the retained LID rows into the
currently mapped phone chat and records the new pair. This is an explicit
archive reassignment; do not use it merely to silence the warning when the
mapping is unverified. Live arrival routing through `resolveLIDChat` is
separate and does not use this startup guard.

Deleting a message, deleting a chat or clearing a chat on the phone **retains
archive rows and marks them** with `messages.phone_deleted_at`. Message tools
expose `deleted_on_phone_at` (ISO time or null), independently of a revoke's
`deleted_at`. Marked content remains listed, searchable and exportable;
`include_deleted=false` continues to hide only revoked messages. A later history
copy preserves the mark. This bookkeeping also runs in read-only mode.

Chat deletion and clearing mark messages up to the action's last-message
anchor, inclusively. A live event without an anchor uses the event time; a
full-sync chat replay without an anchor marks nothing. Individual deletions
match the message ID, chat aliases and direction. Sender metadata cannot
veto that owner-authorized key when its namespace is unresolved or absent.
The bridge does not track stars, so it cannot distinguish starred messages
kept by "clear chat, keep starred"; those may also receive a mark within the
range. No archive row or cached media is removed by these observations.

Phone removals are logged and counted immediately when observed. Chat deletion
and clearing produce a content-free INFO observation; individual delete-for-me
events remain at DEBUG with the message ID, so bulk deletion does not flood INFO.
The event handler then admits work into `messages.db.pending_phone_removals`,
waiting up to one second for the pool/write lock, including brief contention
from the marking worker itself. If the database stays unavailable through that
budget, admission fails: one ERROR says `mark was not queued` and the store
failure counter increments; the observation remains logged/counted, but its
marking work was not saved.

Admitted work has no queue-size limit and survives restart or client replacement
within its 24-hour lifetime.
A dedicated worker starts at bridge startup and is woken by new work; peer
receipts retain their separate worker. Admission loss uses ERROR; an individual
message's identity appears only on an adjacent DEBUG line. Each marking
transaction updates at most 256 rows and its durable count. Failed or cancelled work stays pending and
resumes; only after the final batch commits does `Phone removal complete`
report `marked=<n>` at INFO for a chat-level event. The completion carries both
`chat=<resolved JID>` and `wire_chat=<observed JID>`; the observation uses the
wire identity, so either spelling can be used to correlate the pair.
A failed job yields to other ready work and retries with exponentially growing
delays from one second to a one-minute cap, logging at those attempts.

Completed observations remain for 24 hours after local observation, then expire.
At startup and WhatsApp's offline-sync completion, the worker reapplies unexpired
observations idempotently. A replay reads retained evidence in batches and
writes only newly matched message rows: a round with no new rows changes neither
the messages nor retained observations and makes no WAL commit. This catches an
offline message delivered after its removal patch without adding a query to
message ingestion. Residual window:
a message arriving after the last such replay stays unmarked until another
startup/offline completion within those 24 hours; after expiry there is no retained
evidence to mark a late arrival. Unfinished work expires at the same 24-hour
boundary: one ERROR names the kind and chat when that job is abandoned, then its pending row is removed. A database
outage can delay pruning until the database becomes writable again.
Individual completions and full-sync replays stay at DEBUG. Every observed event
increments `whatsapp_bridge_phone_removals_total` with `kind="delete_for_me"`,
`"delete_chat"` or `"clear_chat"`. Message IDs appear only at DEBUG. Full-sync
replays appear only at DEBUG and do not increment the counter. Empty chat JIDs
are ignored. Full-sync replays clear settled expectations for the matching
own-deletion key, retaining any patch still being sent. They use a silent local
identity lookup. Echoes of accepted bridge deletions are suppressed one per accepted
patch, including repeated deletions with the same key. Each distinct chat's
local aliases are resolved once before sending a delete patch; a lookup failure
refuses the send with a WARN and a safe-to-retry, nothing-sent response. The cache holds at most
512 canonical chat/kind/message keys, evicting the oldest when full. Accepted
expectations each have their own 24-hour deadline, with at most eight per key;
later sends never extend earlier deadlines. A live echo consumes the oldest
unexpired expectation. Unknown outcomes also have independent deadlines, one
hour each and at most eight per key; newer attempts never extend older ones.
A matching event after an unknown outcome is logged and counted as a removal
with `origin=uncertain` on the log line: it may be the bridge's own deletion.
Other observed removals carry `origin=phone`. The counter has no origin label.
An SDK
disconnection returned by SendAppState is an unknown outcome, not proof of
rejection. A disconnected check inside the writer immediately before the SDK
call is definite: HTTP 503, not applied, safe to retry; no echo key is retained.
Identifiable SDK pre-send version/key/encoding failures release keys immediately.
If a removal was already observed while the send was in flight and its outcome
remains uncertain, it is counted once and that expected echo is consumed. A
bridge restart, logout or client replacement clears this in-memory cache, so
a delayed echo may then count as a phone removal.
Accepted own-deletion echoes remain suppressed and uncounted. After accepted
`delete_chat` / `delete_for_me` local cleanup finishes, the bridge silently queues
marks for any rows still retained, including media-removal failures or exhausted
cleanup budgets. This ordering keeps marking out of that local cleanup's write;
a bulk request admits all survivor evidence in one shared admission budget.
Unknown-outcome observations also mark remaining archive rows. Full-sync replays apply marks idempotently while staying out of the counter.

## Rolling back the media-length migration

Run `scripts/backup.sh backup` before deploying the release that distinguishes
undeclared media lengths (NULL) from explicitly empty files (0).
Before returning to an older bridge image, stop the bridge and run this SQL on
its `messages.db`:

```sql
UPDATE messages SET file_length = 0 WHERE file_length IS NULL
  AND media_type IN ('image','video','audio','document','sticker');
```

Older bridge images cannot scan NULL lengths and their `/api/download` fails
without this conversion. The conversion loses the undeclared/empty distinction;
older images also write ambiguous zeroes again. The new migration is one-time,
so those later zeroes are not automatically reconverted when rolling forward.
Keep the pre-upgrade backup as the recovery point; see
[the backup and restore procedure](DOCKER.md).

## Bridge refuses to start

Read `docker compose logs bridge` for `Refusing to start: invalid ...` (or the
named boolean/tool-policy error). The single ERROR line lists all bad variables;
JSON logging keeps the same structured format. Fix every listed variable in the
stack's environment and recreate the container. Under `restart: unless-stopped`,
invalid configuration makes the container restart in a loop until corrected.

`WHATSAPP_MEDIA_MAX_BYTES` accepts decimal bytes; write `0` for no limit.
Spellings such as `-1`, `+1`, `50MB`, `256M`, `1e9`, `268_435_456`, `0x10000000`,
a quoted number, a trailing comment or `unlimited` used to silently select
256 MiB and now stop startup. `WHATSAPP_MEDIA_RETENTION_DAYS` accepts at most
`106751`; larger values used to overflow, potentially disabling retention or
sweeping nearly all cached media. Empty values retain the defaults.

Startup I/O errors exit with status 1 after cleanup. QR attempts are bounded
to three; after they expire the bridge stays alive serving REST. Health and
logs explain that a new QR requires a bridge restart or operator pairing restart.
Restart the pairing through the private operator listener, or restart the
container to begin another sequence. Normal shutdown exits 0.

## Authentication Issues

- **Pairing fails with `Client outdated` or HTTP 405**: Update to the latest
  release and rebuild the bridge. WhatsApp periodically raises the minimum
  supported linked-device client version, which can make older whatsmeow builds
  fail before pairing completes.
- **QR Code Not Displaying**: Restart the bridge. Check terminal QR code support.
- **Device Limit Reached**: Remove a linked device from WhatsApp Settings > Linked Devices.
- **No Messages Loading**: Initial sync can take several minutes for large chat histories.
- **`Refusing to start: another whatsapp-bridge already holds this store (pid N)`**:
  a second bridge is running against the same `store/` directory (typically a
  service-managed instance plus a manual `./whatsapp-bridge`). Two bridges on one
  session evict each other in a loop and silently stop saving messages, so the
  newcomer exits instead. Stop the other process, or use a different working
  directory. The lock (`store/.bridge.lock`) is released automatically when the
  holder exits or crashes; no cleanup is needed.
- **Out of Sync**: Back up `whatsapp-bridge/store`, then move
  `whatsapp-bridge/store/whatsapp.db` aside and re-authenticate. Keep
  `messages.db` unless you intentionally want to discard local message history.
- **Bridge returns 401 Unauthorized**: Restart the bridge so it creates
  `.bridge-token` next to `WHATSMEOW_DB_PATH`, then restart the MCP server. If
  the MCP server cannot read that file, set `WHATSAPP_BRIDGE_TOKEN` to the same
  value in both environments.
- **Bridge returns 403 Forbidden for Host**: Use `WHATSAPP_API_URL` with
  `http://127.0.0.1:<port>/api`, `http://localhost:<port>/api`, or
  `http://[::1]:<port>/api`; custom hostnames and missing ports are rejected.
- **Bridge returns 403 Forbidden for media_path**: Move the file into
  `~/.local/share/whatsapp-mcp/outbox` or add its absolute parent directory to
  `WHATSAPP_MEDIA_ROOTS`.

## "My agent says a chat is quiet"

An empty `list_messages` result means "nothing in the archive", which is not the
same as "nothing was said". The archive holds what the phone pushed at pair time
plus everything that arrived since, so it can start late, miss the days the
bridge was down, and list chats whose metadata synced while their history never
did. An agent that does not check will state a hole as fact.

Ask the archive what it actually has, with the `coverage` tool
([TOOLS.md](TOOLS.md#coverage)) — read-only, works while the bridge is down:

- `first_message_time` earlier than the period in question? If not, the answer
  is "never synced", not "quiet".
- `gaps`: windows with no message in **any** chat. A multi-day gap across every
  conversation is a sync outage, not silence.
- `chats_without_messages`: chats known by name with zero messages stored.

Scope it with `after`/`before` when old sync artefacts crowd out the hole you
care about, or with `chat_jid` to ask about one conversation. Then
`coverage(by_chat=True)` lists *which* chats to backfill, worst first, with a
`stub_only` flag for the ones holding nothing but a pair-time history-sync stub.

To fill a hole, ask the phone for one chat with `request_history(chat_jid)`
(or `POST /api/history`, see
[CONFIGURATION.md](CONFIGURATION.md#requesting-history-for-a-single-chat-on-demand)).
It is anchored on the oldest message already stored, arrives asynchronously, and
the phone decides how much it returns — messages it deleted itself are gone. For
a full backfill instead, re-pair once with `--full-history-pair`.

## "The number was added to a group and the earlier messages are missing"

When someone adds a number to a group, WhatsApp can offer to share the group's
recent messages with the new member. When the encrypted share bundle reaches
the bridge, it downloads and decrypts it with whatsmeow, inflates its zlib
payload, and imports the messages through the regular history-sync writer.

The adder's client uploads
the messages as one encrypted bundle and sends a message that only points at
it. Both live delivery and a share replayed inside history sync are recognised:

```text
Group history bundle seen in <group>@g.us (message <id>, from_me=false): 42 messages, oldest in window 1700000000, oldest in bundle 1700003600, 1 history receivers, 3 other receivers; shared history recognised
```

How to read it:

- The line means a share message reached this bridge. `from_me=true` is the
  copy of a share this account made itself; the two receiver counts say how many
  accounts were to get the history and how many were not. The timestamps are the
  values WhatsApp sent, as sent.
- Every such message also increments
  `whatsapp_bridge_group_history_shares_total` on `/metrics`. It counts
  messages, not adds: one add can produce more than one (a bundle and a notice,
  or a redelivery), and the counter starts again at `0` when the bridge
  restarts.
- **No line is weaker evidence than a line.** It needs `WHATSAPP_LOG_LEVEL` at
  `INFO` or lower, the share has to arrive live or inside history sync while the
  bridge is running,
  and a message this device could not decrypt never gets that far.

`request_history` does not fetch the bundle: it asks the account's **own
phone** for messages older than the oldest one stored, and it cannot name a
bundle. Whether that phone, once it has processed the share itself, returns the
shared messages on such a request (or at a re-pair with `--full-history-pair`)
has not been observed; do not count on it.

Recognition alone does not prove import: a notice has no downloadable bundle.
Check the subsequent history-sync summary and the oldest stored message with
`list_messages(chat_jid=…, sort_by="oldest", limit=1)`. A failed download,
integrity check or decode produces a generic warning; paths, keys and receiver
lists stay out of the bridge's share diagnostic. Imports run in the background,
one at a time with at most one waiting job, and are cancelled during shutdown.
Each job has a two-minute budget, a 16 MiB compressed limit, a 4 MiB inflated
limit and a 5,000-message limit checked before allocating the decoded protobuf.
Oversized bundles and jobs refused by the queue produce a warning and no rows.
Own-phone history rows are written before their share bundles are queued.
Nested share messages are counted
and logged but their bundles are not followed. Regular history chunk retries
and store-failure accounting still apply after decoding. Only a group origin is
accepted; every conversation and any explicit message chat key must match that
group. A bundle containing another chat is refused in full before import, even
when its encryption and hashes are valid. The bundle imports group identity and
messages only; its sender's read state, disappearing-message settings and other
conversation metadata do not override this account's state. Ordinary history
sync from the account's own phone still updates those fields. A shared row's
`FromMe` flag belongs to the exporting participant and is never trusted. Rows
attributed to the receiving account's phone number or LID are skipped and counted
in the import summary; genuine own messages arrive through live delivery or the
account's own phone history. Missing/invalid participants remain inbound with
unknown attribution. Peer poll updates are ignored. Shared copies never overwrite
any existing row, including a position or a duplicate key in the same bundle.
Chat activity uses newly committed stored timestamps, not an overlapping copy's
timestamp.

WhatsApp controls whether a share reaches this linked device; this path has
synthetic encrypted HTTP test coverage, not a paired-phone guarantee. If the
bundle is unavailable, an account already in the group can export its archive
with `export_messages`.

## "Messages are out of order after an image rollback"

Every timestamp in `messages.db` is stored in one spelling (UTC, `+00:00`, fixed
width — see [ARCHITECTURE.md](ARCHITECTURE.md)), because the filters and
`ORDER BY` compare those strings directly. Releases before the canonical
spelling let the SQLite driver stamp the local offset of the machine on the row,
so an operator who pins the image back to one of them for a day and then rolls
forward leaves rows the current release sorts and filters by wall clock: a row
written in a `-03:00` zone carries the local hour, so it sorts three hours
earlier than the instant it stands for, and an `after` / `before` bound can miss
it entirely.

Nothing to do — the bridge repairs itself. Every start probes each time column
for a value that is not in the canonical spelling and re-runs the rewrite for
the columns that hit, logging what it changed:

```text
[WARN] Timestamp migration: repaired 412 messages.timestamp value(s) written by an older bridge after the migration ran
```

If instead the log says values *could not be parsed*, those rows keep their old
spelling and stay wrong, and the bridge re-reads that column at every start. The
line just above each summary names the table, the column and the rowid:

```text
[WARN] Timestamp migration: leaving messages.timestamp rowid=871 unchanged: unrecognised timestamp "20/09/2026"
```

Fix or delete those rows with the bridge stopped
(`sqlite3 store/messages.db "UPDATE messages SET timestamp = '2026-09-04 20:13:09+00:00' WHERE rowid = 871"`);
the next start picks the change up and stops warning.

## Pulling the images from GHCR

- **`docker compose pull` fails with `denied`**:

  ```text
  Head "https://ghcr.io/v2/tauri-epo/whatsapp-mcp-server/manifests/latest": denied: denied
  ```

  Both packages are public and anonymous pulls work, so this is almost never
  the package. It is the Docker client on the host presenting a **stale
  credential**: an old `docker login ghcr.io` whose token has since expired or
  lost `read:packages` still sits in `~/.docker/config.json`. GHCR rejects that
  token instead of falling back to anonymous access, and the rejection reads
  exactly like a private-package error. Mind whose config it is: a stack
  deployed by a manager (Komodo, Portainer) pulls as root, so root's
  `config.json` is the one that counts, not yours.

  **Fix**, as the user that runs the deploy (`sudo -i` for a root-owned stack)
  and from the stack's own directory, because `docker compose` needs the file:

  ```bash
  docker logout ghcr.io                        # drop the stale credential
  cd /path/to/stack                            # wherever the stack lives
  docker compose pull                          # anonymous pull; public package
  ```

  With a stack manager, redeploying from its UI after the `docker logout` does
  the same thing.

  **Confirm the package is public** before chasing anything else — an anonymous
  pull token and one manifest request, from any machine:

  ```bash
  token=$(curl -s "https://ghcr.io/token?scope=repository:tauri-epo/whatsapp-mcp-server:pull" \
    | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
  curl -sI -H "Authorization: Bearer $token" \
    -H "Accept: application/vnd.oci.image.index.v1+json" \
    https://ghcr.io/v2/tauri-epo/whatsapp-mcp-server/manifests/latest | head -1
  # HTTP/2 200 (or HTTP/1.1 200 OK) <- public. A 401 or 403 means it is private.
  ```

  A 200 there next to a `denied` from `docker compose pull` proves the
  credential is at fault. Visibility itself is a one-time switch in GitHub
  (Packages > package > Package settings > Change visibility), see
  [DOCKER.md](DOCKER.md#published-images).

## Published HTTPS endpoint

- **`certificate verify failed: certificate has expired`**: the certificate
  serving your published MCP endpoint (`https://<host>.<tailnet>.ts.net/mcp`)
  has expired. Direct clients fail at the TLS handshake, before any MCP or HTTP
  error, so the message names no chat, tool or container:

  ```text
  ssl.SSLCertVerificationError: [SSL: CERTIFICATE_VERIFY_FAILED] certificate verify failed: certificate has expired
  ```

  PowerShell reports the same condition as
  `Invoke-WebRequest: The remote certificate is invalid according to the
  validation procedure`, and `curl` as
  `SSL certificate problem: certificate has expired`.

  Expect this to be invisible at first. Clients that reuse a long-lived session
  or their own trust store (`npx mcp-remote`, for example) can keep working
  after the certificate expires, so the first symptom is usually a *new* direct
  client — a bulk-export script, a monitor — failing while your agent still
  answers.

  **Cause.** The bridge and MCP containers never terminate TLS; they bind
  loopback and something on the host publishes them (`tailscale serve`, a
  reverse proxy). Tailscale's certificates are short-lived, and renewing them
  is the **host's** job, not the container's. `tailscale serve` renews while
  `tailscaled` keeps running; a certificate fetched once with `tailscale cert`
  into files for a proxy is *not* renewed by anything unless you scheduled it.
  Restarting or rebuilding the containers changes nothing.

  Note that `bridge_status` reports `ok: true` here, correctly: it checks the
  bridge over loopback and knows nothing about the published endpoint — unless
  you tell it where that endpoint is. Set `WHATSAPP_PUBLIC_URL` to the URL your
  clients use and the same call answers the question before a client does:

  ```jsonc
  "endpoint_cert_expires_at": "2026-10-07T21:52:11Z",
  "endpoint_cert_days_left": -3,
  "endpoint_cert_error": "certificate verify failed for myserver.tail1234.ts.net:443: certificate has expired"
  ```

  It is one TLS handshake with no request, cached for an hour, and it cannot
  make `bridge_status` fail; see
  [Watching the published certificate](CONFIGURATION.md#watching-the-published-certificate).
  It only watches — renewing is still the host's job, below.

  **Fix**, on the host that serves the endpoint:

  ```bash
  # Serving through tailscale serve: confirm what is published, then re-apply.
  tailscale status                                       # tailscaled up?
  sudo tailscale serve status
  sudo tailscale serve --bg --https=443 http://127.0.0.1:8000

  # Serving through a reverse proxy from certificate files: reissue and reload.
  sudo tailscale cert <host>.<tailnet>.ts.net            # writes .crt / .key
  sudo systemctl reload nginx                            # or your proxy
  ```

  **Verify** the certificate the endpoint actually serves, from any machine on
  the tailnet:

  ```bash
  echo | openssl s_client -connect <host>.<tailnet>.ts.net:443 \
      -servername <host>.<tailnet>.ts.net 2>/dev/null \
    | openssl x509 -noout -dates
  # notBefore=...
  # notAfter=...   <- must be in the future
  ```

  Then re-run the client that failed. If you front the endpoint with a proxy
  and reissue certificates by hand, put that `openssl` line in a cron job on
  the host: nothing in this repo watches the expiry date for you.

## The MCP server cannot read `messages.db` on a read-only store

- **Reads fail with `database error: unable to open database file` or
  `attempt to write a readonly database` although the file exists**, and you
  mounted the store `:ro` into `mcp` (or run it as a different user). SQLite
  must create `messages.db-shm` to read a WAL database; when the bridge is
  running it has already created it and the reader only attaches, but once the
  bridge has stopped cleanly the `-wal` / `-shm` files are gone and a reader
  that cannot write the directory has nothing to attach to. To confirm: the
  error is `unable to open database file` although `messages.db` exists (a
  missing file says `messages.db not found` instead), `ls` of the store shows no
  `messages.db-wal` / `messages.db-shm`, and `docker inspect <mcp container>`
  lists the store mount with `"RW": false`. Start the bridge, or give `mcp` a
  writable store (the default compose layout). The measurements
  are in [DOCKER.md](./DOCKER.md#the-store-read-only-in-the-mcp-container).
- **Every read fails with `unable to open database file`, bridge running or
  not, and `mcp` runs as another user than the bridge**: the bridge keeps
  `messages.db` and `whatsapp.db` `0600` and sets them back to that at every
  start (its log says `Tightened ... to 0600` the first time). Run both
  processes as the same user, as the images and the compose file do (uid 1000);
  a group that used to be able to read the files no longer can.

## `messages.db not found at <path>`

- **Every read tool answers `internal: messages.db not found at <path>: the
  bridge has not created it there, or the path is wrong. The path comes from
  WHATSAPP_DB_PATH, ...`** (a tool that wraps database errors prefixes it with
  `database error:`). The MCP server only
  *reads* `messages.db` (the bridge owns and writes it) and opens it read-only,
  so a path where nothing exists is an error instead of a new empty database
  that answers every query with "no such table" or an empty list. The path in
  the message is the one the server resolved: `WHATSAPP_DB_PATH` if set,
  otherwise `WHATSAPP_STORE_DIR/messages.db`, otherwise `../whatsapp-bridge/store/messages.db`
  relative to the server. Check that it is the directory the bridge writes to
  (`docker compose exec bridge ls /app/store`; in compose both services mount
  the `whatsapp-store` volume at `/app/store`) and that the bridge has started
  at least once. `bridge_status` keeps working without the file, and
  `whatsapp.db` (`WHATSMEOW_DB_PATH`) is opened the same way but its absence is
  tolerated by the tools that use it. No `messages.db` is created in the wrong place, so
  there is nothing to delete once the path is fixed. (Reading a database that
  does exist may still create its `-shm` file next to it.)

## whisper configured but not reachable

- **`bridge_status(detail=true)` answers `"whisper": { "configured": true, "backend": "url",
  "reachable": false }`**, and with `TRANSCRIBE_ON_INGEST=1` the MCP log repeats
  `transcribe_on_ingest: the whisper backend is unavailable (...)` once per
  round. The MCP server probes `WHISPER_URL` from inside the mcp container,
  which shares the bridge's network namespace. Check from the same place:

  ```bash
  scripts/smoke.sh --project whatsapp-mcp     # step 5 probes WHISPER_URL and names the address
  docker compose exec mcp python -c 'import urllib.request; urllib.request.urlopen("http://whisper:8178/")'
  ```

  The usual causes, in order: the whisper project is not running (`docker ps`
  from its directory); it is not on this stack's network (`docker network
  inspect whatsapp-mcp_default` must list it; a stack recreated with `down` and
  `up` gets a fresh network the whisper container is no longer attached to, so
  restart the whisper project); `WHISPER_URL` names something the bridge cannot
  reach (a service name only resolves on a shared network, and the host's own
  loopback is not reachable from a container); or the server is still
  downloading its model on first start (`scripts/smoke.sh --wait 120` gives it
  time). The compose for such a server is in
  [Voice-note transcription](DOCKER.md#voice-note-transcription).

## Two accounts on one host

Two compose projects of this repo on one box
([Several instances on one host](DOCKER.md#several-instances-on-one-host)).

- **`Bind for 127.0.0.1:8000 failed: port is already allocated` on the second
  `up`**: both stacks publish the MCP endpoint on the same host port. Set a
  different `WHATSAPP_MCP_PORT` in the second stack's `.env` (or its manager
  Environment) and point that stack's `tailscale serve` mapping at it.
- **A file dropped in the outbox for one account is visible to the other
  agent**, or `send_file` from one stack finds the other's files: the two
  projects were started from the same checkout, so `./outbox` (and any other
  bind mount) is the same directory. `COMPOSE_PROJECT_NAME` separates volumes,
  not paths. Give each account its own checkout, or set a distinct
  `WHATSAPP_OUTBOX` per stack.
- **`Refusing to start: another whatsapp-bridge already holds this store`**:
  two bridges were pointed at one store directory; see
  [Authentication Issues](#authentication-issues). Two accounts need two
  stores, which two projects get by default.

## The phone says the bridge "will be disconnected in 1 day"

Under Linked devices the phone shows, for the bridge's device, "open WhatsApp
on this device to keep it connected". WhatsApp logs a linked device out about a
month after it was last opened, and a connection does not count as opening.

A bridge from v2.1 on prevents it by itself (`WHATSAPP_SESSION_KEEPALIVE_HOURS`,
see [Keeping the linked device](CONFIGURATION.md#keeping-the-linked-device)):
check the log for `Session keepalive: told WhatsApp this linked device is in
use` and reopen the Linked devices screen; the last connection of the device
moves to that minute. If the variable is `0`, or the bridge is older, update
and restart it before the day runs out.

Restarts now honour the last blip saved in the store's `.session-keepalive` file;
the new INFO line says when the next blip is due. To force one after the session
settles, delete that file in the store directory and restart the bridge.

If the device was already logged out, the bridge stays alive and waits for a new QR
scan: `docker compose logs -f bridge`, scan, done. The archive in `messages.db`
is kept; only the session in `whatsapp.db` is replaced.

## Media downloads fail for one chat

- **`download_media` answers `Failed to download media: failed to create chat
  directory inside the store: ...` or `... chat directory is not a real
  directory inside the store`**, and the bridge log repeats it for every
  inbound photo of that chat: `store/<chat_jid>/` is a symlink. The bridge
  writes media through a handle on the store directory and follows no link on
  the way, so a chat directory linked onto another disk no longer receives
  files, and the files behind the link are no longer served. Mount the other
  disk at that path instead (a volume or a bind mount on
  `/app/store/<chat_jid>`), or move the whole store with `WHATSAPP_STORE_DIR`;
  the reasoning is in [the store root](ARCHITECTURE.md#the-store-root).
- **`Refusing to cache media for message ...: refusing media path`** (WARN in
  the bridge log, and the same text from `download_media`): the chat JID or the
  message ID of that row is not a plain file name (a path separator, `..` or a
  control character). The message row is stored as usual; only its file is not
  cached, by design.

## A recent file cannot be downloaded

`download_media` / `read_media` answer `bridge_unavailable` with **"the WhatsApp
CDN refused the request (HTTP 403) for a message only 4m old; its link cannot
have expired yet, so this is not a lost file: try again later"** (404 and 410
read the same way).

The bridge downloads a file by the message's own direct path
(`messages.direct_path`; rows stored before that column existed use the path
cut out of `url`). When the CDN refuses that path and the `url` names something
else, the url's path is tried once as well, which is what the bridge asked for
before it kept the direct path. If both are refused: WhatsApp's CDN keeps a
file for days, so for a message less than six hours old the request is what
failed. The bridge then does not ask the sender's phone to re-upload, and does
not mark the file `media_unavailable`: the next call tries again. Past six
hours, or when the link itself is stamped as expired, the media retry runs as
it always did.

Each refusal leaves one WARN line in the bridge log (`docker compose logs
bridge | grep "CDN refused media"`):

```
CDN refused media for message <message-id> with HTTP 403: message age 4m12s, asked for the message's direct path: /v/ (3 segments, query ccb,oh,oe,_nc_sid, expiry stamp in the future), same object as the url's path, other parameters; url host mmg.whatsapp.net; key 32, sha256 32, enc sha256 32 bytes
```

How to read it:

- **`asked for the message's direct path` / `the path cut out of the stored
  url`**: which of the two the request used. The second means the row has no
  `direct_path` (an older row, or a message that carried none).
- **`/v/ (3 segments, query ccb,oh,oe,_nc_sid, …)`**: the first segment of the
  path, how deep it is, and the names of its query parameters. `no query` is a
  path the CDN cannot authorise; a `?` in the list is a piece that was not
  `name=value`.
- **`expiry stamp in the future` / `in the past` / `no expiry stamp`**: what
  the requested link's `oe` parameter says. A legacy URL can already be expired
  while the message's own direct path works (the case below); a refused link
  stamped `in the past` goes to the media retry.
- **`same as the url's path`**, **`same object as the url's path, other
  parameters`** (the ordinary case: clients add a parameter of their own to
  the url) or **`another object than the url's path`**: how the message's
  `url` relates to its direct path. Only the last one means the two disagree.
- **`url host …`**: the host of the stored url, or `not a plain host name`.
- **`key 32, sha256 32, enc sha256 32 bytes`**: the sizes of the media key and
  the two hashes the row holds. Anything but 32 is a row that was stored wrong.

A second line, `Message <message-id> was downloaded through the path cut out of
its url after its direct path was refused`, means the file arrived anyway. The
pair is still worth reporting: it says which of the two paths the CDN accepts.

The line carries no token, file name or hash, only the shape above, so it can
be attached to a report once the message ID is replaced by a placeholder. A
file that keeps failing with this line while the phone opens it is a bug worth
reporting with it.

## `media_unavailable` on a document the phone still opens

`download_media` / `read_media` answer `media_unavailable` with **"this row
has no direct path for the file; its legacy link expired on <date> (UTC)"**,
followed by the sender's phone answering `NOT_FOUND`
to the media retry.

Media messages carry both a legacy `url` and their own `directPath`, which is
what the phone downloads by. A row can lack `direct_path` because it was stored
before v2.1 / PR #541 or because the message carried none. Its legacy URL's
`oe` stamp may already be expired when the message arrives, even while the
message's own direct path still downloads successfully. The
phone opening the document does not imply it had a local copy. A newer bridge
stores and uses `direct_path`, but cannot reconstruct it from the legacy URL.

A history sync from your own phone that re-delivers this message with its direct
path repairs the missing locator; it can also replace an incomplete download
snapshot with complete media information. A complete stored snapshot keeps its
locator when the replay names a different path. Then retry `download_media`.
An on-demand replay also attempts repair of an existing mapped LID media row.
`Failed optional history media alias ...` warnings mean that alias was left
unchanged; the canonical phone-chat replay is still stored. Pair-time and recent
syncs do not run this extra alias repair.
Shared history bundles skip existing rows and cannot repair them. Call
`request_history(chat_jid, before_message_id=<id>)` with this message's id, then
`download_media` after the replay arrives. The bridge anchors on the first stored
non-pointer message with a strictly later timestamp, or one second after the
target when none exists; same-second rows, reactions and poll votes are skipped.
For a direct chat with a locally known phone/LID mapping, both repair and plain
requests look up the anchor under either spelling. Each outgoing request must
name a spelling allowed by `WHATSAPP_ALLOWED_CHATS`: send the stored spelling
first when allowed, otherwise the typed spelling, and send the twin only if it
is also allowed. Without an allow-list, both known spellings are used (at most
two peer messages per call); groups and chats without a known twin send one. The response
reports the number sent and their phone/LID kinds; a failed second send does not
fail the first request. The phone may ignore a spelling it does not recognise.
Without this option, `request_history(chat_jid)` still
backfills messages **older than the oldest stored one**. WhatsApp controls
whether it answers a mid-history request and re-delivers the direct path;
otherwise ask for the file again. The error
gives only the UTC expiry date, never the URL or its tokens.

## Tool output schema errors

If a client reports `Tool has an output schema but did not return structured
content`, record the client and SDK version, tool name, time, and exact error.
Issue [#623](https://github.com/Tauri-EPO/whatsapp-mcp/issues/623) remains open:
synthetic archives did not reproduce the reported live bot incident. Successful
page projections, FTS queries, untrusted wrapping, domain errors, invalid input
and unreadable databases were exercised without explaining that occurrence.

The MCP server emits one INFO `tool_result` line after each completed tool call:
tool name, duration in milliseconds, result kind, `is_error`,
`has_structured_content`, content-block count and UTF-8 result-byte count. It
logs no arguments or result content. Correlate the incident's tool and time with
this line; `is_error=True has_structured_content=False` is an intentional
text-only error when the success schema cannot accept the error envelope.
`is_error=False has_structured_content=False` on a schema-bearing tool needs
investigation. An unknown tool is logged as `<unknown>` without its supplied
name. JSON logging carries the same fields in the message. Preserve these
diagnostics and the client error for the next incident without attaching chat
content, phone numbers, tokens or live archives.

## App State / LTHash Conflicts

Some WhatsApp account state is managed by whatsmeow in
`whatsapp-bridge/store/whatsapp.db`. If the bridge reports errors like:

```text
SendAppState failed: server returned error updating app state (regular_low):
<error code="409" text="conflict"/>
failed to verify patch v12345: mismatching LTHash
```

then WhatsApp's app-state patch chain for the linked device is out of sync.
This usually affects operations that write chat settings such as archive,
mute, or pin state. Incoming and outgoing messages may still work because
message storage lives separately in `messages.db`.

Known manual resync attempts such as `FetchAppState(..., fullSync=true)` may
still fail on this upstream app-state error class. The practical recovery path
is to reset the whatsmeow session and re-pair:

```bash
# Stop the bridge first.
launchctl bootout gui/$UID/com.whatsapp-mcp.bridge    # or however you manage it

# Back up the whole runtime store.
cp -a whatsapp-bridge/store whatsapp-bridge/store.bak.$(date +%Y%m%d%H%M%S)

# Reset only the whatsmeow session/app-state DB.
mv whatsapp-bridge/store/whatsapp.db whatsapp-bridge/store/whatsapp.db.lthash.bak

# Restart the bridge and scan the new QR code.
cd whatsapp-bridge
./whatsapp-bridge    # or `go run .` during development
```

Do not remove `whatsapp-bridge/store/messages.db` for this recovery unless you
also want to delete the local message archive.

## Messages arrived but could not be read

The bridge records unreadable deliveries separately in `messages.db`, in
`undecryptable_messages`. They contain no message content and create no chat
or message row. They do not affect `list_chats`, unread counts, read receipts,
forwarding, text search or media tools. Until recovered, the delivery is absent
from `list_messages`.

Run `coverage` for the same chat and period and inspect `undecryptable`:
`messages` counts unreadable deliveries still unresolved, `by_reason` separates
failure kinds, `first_time` / `last_time` describe their original send times,
and `requested` counts entries the bridge asked the phone about. Each gap and
per-chat queue item also carries an `undecryptable` count. A gap containing such
deliveries is not silence. Phone/LID twins and ninth-digit spellings count once;
recovered entries or keys already stored under an alias do not count. The same
time bounds and chat policy apply. Older bridges without this table report zeros.
These counts describe only retained evidence (90 days / at most 10,000 entries),
not every historical decryption failure; the counters below track events separately.

| Entry field | Meaning |
| --- | --- |
| `id`, `chat_jid` | Message identity and canonical conversation JID |
| `sender`, `sender_server`, `is_from_me` | Sender identity and direction |
| `wire_chat`, `wire_sender` | Original wire JIDs used for live and restored requests |
| `timestamp` | Original send time, retained on repeated failures |
| `observed_at` | First observed failure time, retained on repeated failures |
| `reason` | The failure category used by the metric below |
| `rerequest` | Whether phone recovery is eligible (zero for view-once) |
| `requested_at` | NULL until the bridge successfully sends its request |
| `recovered_at` | First successful recovery; these entries only preserve retry timestamps |

Inspect a suspected gap without changing the database (example identifiers):

```sh
sqlite3 -readonly /path/to/store/messages.db "SELECT id, timestamp, reason, requested_at FROM undecryptable_messages WHERE chat_jid='5511999999999@s.whatsapp.net' ORDER BY timestamp;"
```

The content-free `Undecryptable delivery` WARN names the canonical chat, ID,
sender, `unavailable`, `unavailable_type` and `decrypt_fail_mode`.
`whatsapp_bridge_undecryptable_total{reason}` separates `unavailable`,
`unavailable_view_once`, `decrypt_failed` and `decrypt_failed_hidden`.
Status feeds, broadcast lists, newsletters, peer stanzas and hidden failures
get diagnostics only; entries and requests cover user chats and groups.

After 30 seconds for sender retries, an eligible entry enters a bounded phone
recovery queue, subject to the chat allow-list at admission and execution.
Only a connected, logged-in session sends requests. A visible unavailable
stanza may already have triggered a whatsmeow phone request; the delayed
fallback can ask again if its entry remains. Missing group sender keys also
set IsUnavailable without that initial request. View-once unavailability is
excluded. Read-only deployments record unreadable deliveries without asking
the phone. Automatic recovery also requires `request_history` to be available
under both the deployment and runtime tool policies, checked at admission and
execution. Whatsmeow's own request for an `<unavailable>` stanza is outside
the bridge's control, including in a read-only deployment.

One worker retries pending jobs oldest first for up to four hours from the
first observed failure (not the original send time), with a
20/hour token bucket and burst five. Authenticated startup and reconnect load
eligible, unrequested entries observed in the last four hours, oldest first up to 256
pending slots; restored jobs keep their remaining lifetime and overflow stays
in the table for a later restore. A successful
request sets `requested_at`, preventing another request after a restart.
Jobs belong to the client/account that received the delivery. Logout clears
the queue and its durable entries; starting an unpaired client or replacing
it with a different account also discards the previous account's evidence.
If diagnostic cleanup fails, recovery remains disabled until a retry succeeds.
This cleanup runs after session keys are wiped and cannot make a successful
operator session wipe fail.
`whatsapp_bridge_undecryptable_rerequests_total{result}` counts `sent` requests,
`failed` attempts (which spend their token), `rate_limited` once per waiting job,
`dropped` live queue capacity refusals, `expired` pending jobs and `policy`
refusals once per retained entry per process, including across restores.
`blocked` counts evidence discarded while account cleanup is pending, including
view-once deliveries; these are separate from queue-capacity `dropped` refusals.
The restore window matches the four-hour job lifetime, so expired evidence
is not admitted again by a reconnect.

A readable redelivery marks its entry recovered and keeps the earlier original send
time, including after a restart and across known phone/LID chat aliases.
The recovered row is inserted at that original send time, so a reader that
has already paged past it by time will not see it appear in a later page.
An enabled message webhook announces the message when it arrives; revisit
the earlier time window or look up its ID to read the recovered row.
The sender namespace and direction must match too: a different group member
reusing an ID cannot consume that evidence or inherit its timestamp. Repeated
failures under the other namespace reuse the existing entry and request.
That time is recovered before the transaction and also drives chat activity
and webhooks; the recovery stamp follows a successful commit, so a bookkeeping failure
cannot roll back readable history. The request worker marks stale entries recovered
whose readable message already exists. Invalid stored wire identities are
skipped without marking the request sent.
Cleanup retries a busy database even during shutdown. Startup also marks
healed entries recovered, including requested ones, by exact chat and sender namespace;
verified phone/LID alternatives are reconciled on normal message writes.
An evidence-write failure is a WARN, separate from the archive-row loss metric.

Live decoded control stanzas clear their own entries; a live revoke clears
its target only when its sender and direction match, including verified
phone/LID sender aliases. History controls and empty phone placeholders keep
their evidence. Deleting a chat clears entries under its aliases up to the
deletion anchor. Startup and the existing worker (at most once daily) remove
evidence older than 90 days and keep at most 10,000 entries. At the cap,
recovered entries are evicted first, oldest recovery first, then the oldest
unresolved deliveries; insert-time trimming follows the same order.
Recovered entries keep the original send time for later retries, but are excluded
from unreadable counts and requests; retention deletes them after seven days.
A message recovered from the phone and later resent by its sender can be
announced twice, with the same ID and the same original timestamp.
Unrecovered entries otherwise remain diagnostic evidence after the recovery
window closes. The table's row count covers only retained evidence; the metrics
count observed deliveries and recovery outcomes separately.
To trim evidence sooner, stop the bridge, back
up `messages.db`, then run the following against that stopped database:

```sh
sqlite3 /path/to/store/messages.db "DELETE FROM undecryptable_messages WHERE timestamp < strftime('%Y-%m-%d %H:%M:%S+00:00', 'now', '-30 days');"
```

In chats with disappearing messages, once the phone timer deletes a message,
neither a resend request nor `request_history` can recover it. Check the phone
promptly when an unreadable delivery appears.

## Messages that used to be in the archive are gone

Use `coverage(chat_jid="5511999999999@s.whatsapp.net")` and inspect `removed`.
A gap may have been emptied locally: compare it with
`removed.first_message_time..last_message_time`, or re-run `coverage` scoped to
the gap. This range covers every known removal path (unknown times ignored). A deletion last week may concern much older messages. Only `local_delete`
removals may return through `request_history` from the phone; `chat_delete`
and `delete_for_me` mirror deletion WhatsApp already accepted, so the phone
no longer has them. The audit starts with this bridge
version and cannot explain earlier removals or a swapped database file.

`whatsapp_bridge_messages_removed_total{path="local_delete"}` counts committed
removals since process startup. All four path labels appear, including zeroes.
One INFO line per affected chat per operation reports `Message removal: path=… chat=… count=… orphan=…`;
IDs appear only at DEBUG, capped at the first 20 per chat plus a remaining count.

| Path | Meaning |
|---|---|
| `local_delete` | `/api/delete` with `for_everyone=false`, local archive only |
| `chat_delete` | Local cleanup after an accepted `/api/chat/delete` |
| `delete_for_me` | Local cleanup after an accepted `/api/delete-for-me` |
| `orphan` | Reaction or poll-vote pointer whose target was removed |

The bridge-owned `message_removals` table holds IDs, chat JIDs, times and the
removal path only: no content, sender or media. It is included in operator
exports and snapshots. Repeating a removal replaces that key's earlier audit;
restoring the message retains its audit but coverage excludes live keys.

The table is not pruned automatically. Each key retains one row: roughly the
UTF-8 byte lengths of its message ID and chat JID, two 25-byte timestamps when
known, a path of up to 13 bytes, plus SQLite record/page and index overhead.
The primary-key index and one chat/time index repeat key data, so budget a
few hundred bytes per typical row; actual size depends on key lengths and
SQLite page utilization. Coverage uses chat/time indexes for scoped reads.

Intentionally, `chat_delete`, `delete_for_me` and their orphan tombstones retain
chat JIDs and message times in the operator audit, including after the chat row
is gone. The table, exports and per-chat INFO lines retain this content-free
evidence. Agent-facing coverage names conversations for every known path:
`removed.by_chat` maps each canonical conversation JID to
`{"messages": n, "by_path": {path: count}}` (zero paths omitted), including emptied
chats. It keeps the 50 largest conversations with `removed.truncated` for overflow,
honours the chat allow-list, and includes every known path in the message-time
range. Unknown paths contribute counts under their own `removed.by_path` name
only, without chat names or a recovery claim. An existing per-chat queue item
still reports its own removal count. Coverage counts one message ID per canonical
conversation, even if both twin spellings left tombstones; erasure takes
precedence. A later accepted chat deletion relabels previous local-only audit
entries through its anchor (unknown times included), and delete-for-me relabels
its listed IDs across aliases, so those entries stop advertising recoverable
history. Counters and audit lines still describe the physical rows removed by
each operation.

The table is not pruned automatically; single-copy messages are aggregated without
window ranking, and only duplicate twin copies need de-duplication.
An operator may trim old audit evidence manually with the bridge stopped,
after taking a backup. This permanently loses the ability to explain those
removals; choose the retention date deliberately:


```sh
sqlite3 store/messages.db "DELETE FROM message_removals WHERE removed_at < '2026-01-01 00:00:00+00:00';"
```

Deleting rows frees pages for reuse; it does not necessarily shrink the file.

Read absent keys without modifying the database:

```sh
sqlite3 -readonly store/messages.db "SELECT r.id, r.chat_jid, r.message_timestamp, r.removed_at, r.path FROM message_removals r WHERE r.chat_jid='5511999999999@s.whatsapp.net' AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.id=r.id AND m.chat_jid=r.chat_jid) ORDER BY r.removed_at;"
```

This query checks one stored spelling only. Repeat it for the confirmed `@lid`
and the other Brazilian ninth-digit spelling when present;
`coverage(chat_jid=...)` resolves those spellings for you and recognizes a live
row restored under an alias. For a LID recorded in `lid_chat_migrations`,
coverage prefers its pinned phone over a later changed live mapping, including
both Brazilian ninth-digit spellings; it keeps the reassigned phone separate.

Revoke keeps the live row with `deleted_at`; disappearing-message settings do
not run a row-deletion timer. Legacy LID migration moves rows to the phone chat
and does not tombstone them. Media retention deletes cached bytes, not messages.
