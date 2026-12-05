package main

// One canonical spelling for every timestamp the bridge writes to messages.db.
//
// Until this file existed, every write bound a time.Time and let the SQLite
// driver render it. modernc.org/sqlite with `_time_format=sqlite` writes the
// time in whatever location the time.Time carries, so a row stored from a
// whatsmeow event (time.Unix -> Local) got "…-03:00" while a row stored from a
// UTC value got "…+00:00", and older stores also hold Go's time.Time.String()
// form ("… -0300 -03"). Three consequences, all bugs:
//
//   - `ORDER BY timestamp` and `timestamp > ?` compare the strings, so rows
//     with different offsets sort and filter by wall clock, not by instant: a
//     -03:00 row carries the local hour, so it sorts three hours earlier than
//     the instant it stands for.
//   - a bound time.Time cannot be compared against a column whose rows use a
//     different offset, which is why the readers grew expression wrappers that
//     defeat the index.
//   - clients that read last_message_time / last_read_time straight out of a
//     tool result saw two different offsets in the same response (issue #270).
//
// The fix is to format the string here: UTC, seconds resolution, explicit
// "+00:00" offset. Every row then has the same width and the same offset, so
// lexicographic order is chronological order and a bound value is directly
// comparable. migrateCanonicalTimestamps rewrites existing rows, and probes for
// stragglers at every start.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// dbTimeLayout is the canonical on-disk spelling. Values are always rendered
// after .UTC(), so the "-07:00" token always comes out as "+00:00"; it is
// spelled as a layout token rather than a literal so a caller that forgets the
// .UTC() produces a wrong-but-parseable value instead of a lie.
const dbTimeLayout = "2006-01-02 15:04:05-07:00"

// dbTime renders t for storage in any TIMESTAMP column of messages.db.
// Sub-second precision is dropped on purpose: WhatsApp timestamps have
// one-second resolution, and a fixed-width string is what makes the plain
// string comparison in SQL a chronological one.
func dbTime(t time.Time) string {
	return t.UTC().Format(dbTimeLayout)
}

// canonicalTimeConnector opens messages.db connections that render every
// time.Time bound as a query argument with dbTime. Calling dbTime at each
// write site was the rule, and a site that bound the raw value still wrote
// the value's own offset (issue #270, then d458e0d and 9a651ab): the
// connection now does it, so a raw time.Time and dbTime(t) store the same
// text, and a bound used in a comparison is spelled like the column. Like
// dbTime, it keeps whole seconds: a raw bound of 20:10:08.5 compares as
// 20:10:08. Reading is unchanged: a scanned TIMESTAMP column still parses
// into a time.Time through _time_format=sqlite.
//
// base comes from sqlite.NewConnector, so connections are the package-level
// driver's, with whatever functions or hooks are registered on it.
type canonicalTimeConnector struct {
	base driver.Connector
}

func (c canonicalTimeConnector) Driver() driver.Driver { return c.base.Driver() }

func (c canonicalTimeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	full, ok := conn.(sqliteConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("sqlite driver connection %T lacks a context method database/sql uses", conn)
	}
	return canonicalTimeConn{full}, nil
}

// sqliteConn is what database/sql asks of a modernc.org/sqlite connection
// (the optional interfaces its NewConnector documentation says a wrapper must
// forward). Embedding it keeps them visible through the wrapper.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type canonicalTimeConn struct{ sqliteConn }

// Unwrap returns the driver's own connection, for conn.Raw callers that need
// a modernc-specific method and for the driver's helpers that look through
// wrappers.
func (c canonicalTimeConn) Unwrap() driver.Conn { return c.sqliteConn }

// CheckNamedValue runs before the driver sees an argument (the driver has no
// checker of its own, which TestSQLiteDriverHasNoNamedValueChecker pins, so
// this one applies to Exec, Query and prepared statements alike). It does the conversion database/sql would do without
// it (driver.Valuer such as sql.NullTime, pointers, named types), then
// renders a resulting time.Time with dbTime.
func (canonicalTimeConn) CheckNamedValue(nv *driver.NamedValue) error {
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	if t, ok := v.(time.Time); ok {
		v = dbTime(t)
	}
	nv.Value = v
	return nil
}

// dbTimeLayouts are every spelling a bridge release (or its SQLite driver) has
// ever written into a TIMESTAMP column, canonical form first. They are listed
// literally rather than imported from the driver because the driver's exported
// list lives in a cgo file and is an implementation detail.
var dbTimeLayouts = []string{
	dbTimeLayout,                              // canonical
	"2006-01-02 15:04:05.999999999-07:00",     // driver write form with `_time_format=sqlite`
	"2006-01-02T15:04:05.999999999-07:00",     // same, RFC3339-ish `T` separator
	"2006-01-02 15:04:05 -0700 MST",           // Go time.Time.String(), the modernc default
	"2006-01-02 15:04:05.999999999 -0700 MST", // same, with fractional seconds
	time.RFC3339,
	"2006-01-02 15:04:05.999999999", // no offset; SQLite reads these as UTC
	"2006-01-02T15:04:05.999999999",
}

// parseDBTime reads any spelling dbTimeLayouts covers back into a time.Time.
func parseDBTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	// time.Time.String() appends a monotonic reading (" m=+0.001") for values
	// derived from time.Now(); it is not part of any layout.
	if i := strings.Index(s, " m="); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	if s == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	for _, layout := range dbTimeLayouts {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised timestamp %q", s)
}

// anchorTime converts a scanned timestamp column into a time.Time. The type
// depends on the query: the driver parses a column declared TIMESTAMP into a
// time.Time on scan, while an expression over one (MAX(...), a CAST) has no
// declared type and comes back as the raw string. A zero time means the value
// could not be read.
func anchorTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case []byte:
		return anchorTime(string(t))
	case string:
		if parsed, err := parseDBTime(t); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

// Change this marker name when adding a timestamp column to the rewrite.
// It is independent of other data migrations and of legacy user_version.
const canonicalTimestampsMigration = "canonical_timestamps_v6_receipts"

// canonicalTimeGlob matches exactly what dbTime produces, so rows already in
// the canonical spelling are skipped by the migration without being parsed.
// GLOB treats '+', '-' and ':' literally.
const canonicalTimeGlob = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]+00:00"

// canonicalTimeColumns are the TIMESTAMP columns the bridge writes that can
// still hold a legacy spelling. chats.ephemeral_setting_timestamp is
// deliberately absent: it is an INTEGER of WhatsApp seconds, not a time
// string. group_members.first_seen/last_seen are absent for the opposite
// reason: that table postdates this migration, so every row it has ever held
// was written through dbTime and there is nothing to rewrite. The same is true
// of pending_receipts.at and messages.phone_deleted_at; these dbTime-only
// additions need no new marker or rewrite.
var canonicalTimeColumns = []struct{ table, column string }{
	{"message_receipts", "at"},
	{"messages", "timestamp"},
	{"messages", "deleted_at"},
	{"chats", "last_message_time"},
	{"chats", "last_read_time"},
	{"chats", "group_announce_updated_at"},
	{"chats", "group_locked_updated_at"},
	{"chats", "group_join_approval_required_updated_at"},
	{"chats", "group_topic_updated_at"},
	{"calls", "timestamp"},
	{"calls", "ended_at"},
	{"polls", "created_at"},
	{"poll_votes", "voted_at"},
	{"labels", "updated_at"},
	{"chat_labels", "updated_at"},
	{"runtime_settings", "updated_at"},
	{"media_cache", "stored_at"},
	{"media_cache", "last_access_at"},
}

// migrateCanonicalTimestamps rewrites every non-canonical value in
// canonicalTimeColumns into the canonical UTC spelling and records its own
// schema_migrations marker. Re-running the rewrite on canonical
// rows changes nothing.
//
// The marker is recorded only when every value was converted. A value nothing
// can parse would otherwise stay in the store forever, sorting and filtering
// wrong on the strength of one startup warning; leaving the store unstamped
// costs a scan per boot and keeps saying so until the row is fixed.
//
// The stamp is not trusted on its own: an operator who pins the image back to a
// release without this migration for a day, then rolls forward, leaves rows in
// the driver's spelling behind a stamped store. A stamped store therefore still
// gets one probe per column at startup (hasLegacyTimeValue) and the rewrite is
// re-run for whichever column the probe hits. A value nothing can parse keeps
// its column hitting the probe at every start, which costs one more pass and
// repeats the warning — the same deal an unstamped store already made, and the
// same cure: fix or delete the row.
func migrateCanonicalTimestamps(db *sql.DB) error {
	stamped, err := migrationApplied(db, canonicalTimestampsMigration)
	if err != nil {
		return fmt.Errorf("failed to read timestamp migration marker: %w", err)
	}

	skipped := 0
	for _, col := range canonicalTimeColumns {
		if stamped {
			legacy, err := hasLegacyTimeValue(db, col.table, col.column)
			if err != nil {
				return fmt.Errorf("failed to probe %s.%s: %w", col.table, col.column, err)
			}
			if !legacy {
				continue
			}
		}
		rewritten, columnSkipped, err := rewriteToCanonicalTime(db, col.table, col.column)
		if err != nil {
			return fmt.Errorf("failed to normalise %s.%s: %w", col.table, col.column, err)
		}
		skipped += columnSkipped
		switch {
		case rewritten > 0 && stamped:
			bridgeLog.Warnf("Timestamp migration: repaired %d %s.%s value(s) written by an older bridge after the migration ran", rewritten, col.table, col.column)
		case rewritten > 0:
			bridgeLog.Infof("Timestamp migration: rewrote %d %s.%s value(s) to UTC", rewritten, col.table, col.column)
		}
	}

	if skipped > 0 {
		bridgeLog.Warnf("Timestamp migration: %d value(s) could not be parsed and stay in their old spelling; "+
			"time bounds and ordering are wrong for those rows until they are fixed or deleted", skipped)
		return nil
	}
	if stamped {
		return nil
	}
	// Timestamp rewrites commit bounded, idempotent chunks and may legitimately
	// remain unmarked when a value cannot be parsed. They cannot use the atomic
	// applyNamedMigration helper; record completion only after every chunk.
	if err := recordMigration(db, canonicalTimestampsMigration); err != nil {
		return fmt.Errorf("failed to record timestamp migration: %w", err)
	}
	return nil
}

// legacyTimeProbeSQL asks for the first value in one column that is not in the
// canonical spelling. GLOB cannot seek, so LIMIT 1 is the only bound there is
// and the cost is one pass over the column: SQLite turns the IS NOT NULL into a
// range and walks a covering index where one exists (messages.timestamp,
// messages.deleted_at, chats.last_message_time, calls.timestamp), reading the
// table otherwise — chats, calls, polls and poll_votes, none of which grow with
// message volume. The LIMIT rarely saves anything, because a rolled-back binary
// writes the newest rows and an index walk reaches those last. Once per start,
// that buys a store that repairs itself after an image rollback.
func legacyTimeProbeSQL(table, column string) string {
	// The table/column names come from canonicalTimeColumns, never from input.
	return fmt.Sprintf(
		`SELECT 1 FROM %[2]s WHERE %[1]s IS NOT NULL AND CAST(%[1]s AS TEXT) NOT GLOB ? LIMIT 1`,
		column, table)
}

// hasLegacyTimeValue reports whether one column still holds a value an older
// bridge wrote in a non-canonical spelling.
func hasLegacyTimeValue(db *sql.DB, table, column string) (bool, error) {
	var hit int
	err := db.QueryRow(legacyTimeProbeSQL(table, column), canonicalTimeGlob).Scan(&hit)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// canonicalTimeChunk bounds how many rows one migration transaction holds, so
// a store with hundreds of thousands of messages does not need all of them in
// memory (or in one write transaction) at once.
const canonicalTimeChunk = 5000

// rewriteToCanonicalTime normalises one column, paging by rowid so the scan
// always makes progress even when a value cannot be parsed. It returns how
// many values it rewrote and how many it had to skip; unparseable values are
// logged and left untouched — an archive row is worth more than a tidy column.
func rewriteToCanonicalTime(db *sql.DB, table, column string) (rewritten, skipped int, err error) {
	// The table/column names come from canonicalTimeColumns, never from input.
	selectSQL := fmt.Sprintf(
		`SELECT rowid, CAST(%[1]s AS TEXT) FROM %[2]s
		  WHERE rowid > ? AND %[1]s IS NOT NULL AND CAST(%[1]s AS TEXT) NOT GLOB ?
		  ORDER BY rowid LIMIT %[3]d`, column, table, canonicalTimeChunk)
	updateSQL := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, table, column) //nolint:gosec // table and column come from canonicalTimeColumns, never from input (see above)

	cursor := int64(math.MinInt64) // no rowid can sort before this
	for {
		batch, err := pendingTimeRows(db, selectSQL, cursor)
		if err != nil {
			return rewritten, skipped, err
		}
		if len(batch) == 0 {
			return rewritten, skipped, nil
		}
		cursor = batch[len(batch)-1].rowid

		tx, err := db.Begin()
		if err != nil {
			return rewritten, skipped, err
		}
		stmt, err := tx.Prepare(updateSQL)
		if err != nil {
			_ = tx.Rollback()
			return rewritten, skipped, err
		}
		for _, row := range batch {
			parsed, parseErr := parseDBTime(row.value)
			if parseErr != nil {
				bridgeLog.Warnf("Timestamp migration: leaving %s.%s rowid=%d unchanged: %v", table, column, row.rowid, parseErr)
				skipped++
				continue
			}
			if _, err := stmt.Exec(dbTime(parsed), row.rowid); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return rewritten, skipped, err
			}
			rewritten++
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return rewritten, skipped, err
		}
	}
}

// pendingTimeRow is one non-canonical value waiting to be rewritten.
type pendingTimeRow struct {
	rowid int64
	value string
}

// pendingTimeRows reads one page of non-canonical values. The rows are fully
// consumed before the caller opens its write transaction: SQLite holds a read
// lock for as long as a statement is stepping.
func pendingTimeRows(db *sql.DB, selectSQL string, cursor int64) ([]pendingTimeRow, error) {
	rows, err := db.Query(selectSQL, cursor, canonicalTimeGlob)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var batch []pendingTimeRow
	for rows.Next() {
		var row pendingTimeRow
		if err := rows.Scan(&row.rowid, &row.value); err != nil {
			return nil, err
		}
		batch = append(batch, row)
	}
	return batch, rows.Err()
}
