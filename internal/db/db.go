// Package db manages the SQLite database connection, schema migrations,
// JSON seed loading, and thread-ID deduplication for the job application tracker.
package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"application-tracker/internal/gmailutil"

	_ "modernc.org/sqlite"
)

// Application represents a single job application in the active hunt tracker.
type Application struct {
	ID               int64  `json:"id"`
	Company          string `json:"company"`
	Role             string `json:"role"`
	CurrentStatus    string `json:"current_status"`
	FirstContactDate string `json:"first_contact_date"`
	LatestUpdateDate string `json:"latest_update_date"`
	DaysSinceUpdate  int    `json:"days_since_update"`
	ChannelOrATS     string `json:"channel_or_ats"`
	EmailUsed        string `json:"email_used"`
	Language         string `json:"language"`
	IsLabeled        string `json:"is_labeled"`
	ThreadCount      int    `json:"thread_count"`
	MessageCount     int    `json:"message_count"`
	ContactOrSender  string `json:"contact_or_sender"`
	LatestSubject    string `json:"latest_subject"`
	Notes            string `json:"notes"`
	GmailLink        string `json:"gmail_link"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

// HistoryEvent represents a historical job hunt email or outreach event.
type HistoryEvent struct {
	ID                  int64  `json:"id"`
	PeriodNumber        int    `json:"period_number"`
	ActiveJobHuntPeriod string `json:"active_job_hunt_period"`
	CareerTransition    string `json:"career_transition"`
	ExitContext         string `json:"exit_context"`
	Date                string `json:"date"`
	YearMonth           string `json:"year_month"`
	Direction           string `json:"direction"`
	CompanyOrSender     string `json:"company_or_sender"`
	SenderEmail         string `json:"sender_email"`
	Subject             string `json:"subject"`
	EmailCategory       string `json:"email_category"`
	MessageCount        int    `json:"message_count"`
	GmailLabel          string `json:"gmail_label"`
	GmailLink           string `json:"gmail_link"`
}

// SeedPayload represents the JSON structure accepted by SeedFromJSONIfEmpty.
type SeedPayload struct {
	Applications  []Application  `json:"applications"`
	HistoryEvents []HistoryEvent `json:"history_events"`
}

// Open opens (or creates) the SQLite database at dbPath and runs schema migrations.
// WAL mode and busy_timeout are enabled for safe concurrent access.
func Open(dbPath string) (*sql.DB, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// A single open connection avoids SQLITE_BUSY write contention under pure-Go modernc.org/sqlite.
	conn.SetMaxOpenConns(1)

	if _, err := conn.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		conn.Close()
		return nil, fmt.Errorf("configure sqlite pragmas: %w", err)
	}

	if err := migrate(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	return conn, nil
}

// migrate creates tables if missing and transparently upgrades legacy column names
// on existing databases without data loss.
func migrate(conn *sql.DB) error {
	const schema = `
	CREATE TABLE IF NOT EXISTS applications (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		company TEXT NOT NULL,
		role TEXT NOT NULL DEFAULT '',
		current_status TEXT NOT NULL DEFAULT 'Applied',
		first_contact_date TEXT NOT NULL DEFAULT '',
		latest_update_date TEXT NOT NULL DEFAULT '',
		days_since_update INTEGER NOT NULL DEFAULT 0,
		channel_or_ats TEXT NOT NULL DEFAULT '',
		email_used TEXT NOT NULL DEFAULT '',
		language TEXT NOT NULL DEFAULT 'EN',
		is_labeled TEXT NOT NULL DEFAULT 'Yes',
		thread_count INTEGER NOT NULL DEFAULT 1,
		message_count INTEGER NOT NULL DEFAULT 1,
		contact_or_sender TEXT NOT NULL DEFAULT '',
		latest_subject TEXT NOT NULL DEFAULT '',
		notes TEXT NOT NULL DEFAULT '',
		gmail_link TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT (datetime('now')),
		updated_at TEXT NOT NULL DEFAULT (datetime('now'))
	);

	CREATE INDEX IF NOT EXISTS idx_applications_status ON applications(current_status);
	CREATE INDEX IF NOT EXISTS idx_applications_company ON applications(company);

	CREATE TABLE IF NOT EXISTS history_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		period_number INTEGER NOT NULL DEFAULT 0,
		active_job_hunt_period TEXT NOT NULL DEFAULT '',
		career_transition TEXT NOT NULL DEFAULT '',
		exit_context TEXT NOT NULL DEFAULT '',
		date TEXT NOT NULL DEFAULT '',
		year_month TEXT NOT NULL DEFAULT '',
		direction TEXT NOT NULL DEFAULT '',
		company_or_sender TEXT NOT NULL DEFAULT '',
		sender_email TEXT NOT NULL DEFAULT '',
		subject TEXT NOT NULL DEFAULT '',
		email_category TEXT NOT NULL DEFAULT '',
		message_count INTEGER NOT NULL DEFAULT 1,
		gmail_label TEXT NOT NULL DEFAULT '',
		gmail_link TEXT NOT NULL DEFAULT ''
	);

	CREATE INDEX IF NOT EXISTS idx_history_period ON history_events(period_number);
	CREATE INDEX IF NOT EXISTS idx_history_year_month ON history_events(year_month);

	CREATE TABLE IF NOT EXISTS oauth_tokens (
		provider TEXT PRIMARY KEY,
		token_json TEXT NOT NULL,
		updated_at TEXT NOT NULL DEFAULT (datetime('now'))
	);

	CREATE TABLE IF NOT EXISTS application_threads (
		thread_key TEXT PRIMARY KEY,
		application_id INTEGER NOT NULL,
		message_count INTEGER NOT NULL DEFAULT 1,
		updated_at TEXT NOT NULL DEFAULT (datetime('now'))
	);

	CREATE INDEX IF NOT EXISTS idx_app_threads_app_id ON application_threads(application_id);
	`
	if _, err := conn.Exec(schema); err != nil {
		return err
	}

	// Normalize any legacy suffixed date/label columns on existing databases in-place.
	for _, rule := range []struct{ table, prefix, target string }{
		{"applications", "first_contact_date_", "first_contact_date"},
		{"applications", "latest_update_date_", "latest_update_date"},
		{"applications", "labeled_", "is_labeled"},
		{"history_events", "date_", "date"},
	} {
		if oldCol := findPrefixedColumn(conn, rule.table, rule.prefix); oldCol != "" && !hasColumn(conn, rule.table, rule.target) {
			stmt := fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", rule.table, oldCol, rule.target)
			if _, err := conn.Exec(stmt); err != nil {
				return fmt.Errorf("rename %s.%s: %w", rule.table, oldCol, err)
			}
		}
	}
	return nil
}

func findPrefixedColumn(conn *sql.DB, table, prefix string) string {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err == nil {
			if strings.HasPrefix(strings.ToLower(name), prefix) {
				return name
			}
		}
	}
	return ""
}

func hasColumn(conn *sql.DB, table, col string) bool {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err == nil {
			if strings.EqualFold(name, col) {
				return true
			}
		}
	}
	return false
}

// SeedFromJSONIfEmpty loads initial applications and historical events from a JSON
// seed file if seedPath is non-empty, exists on disk, and the target tables are empty.
// Keeping seed loading optional and idempotent allows private seed files to live
// outside version control alongside deployment scripts.
func SeedFromJSONIfEmpty(conn *sql.DB, seedPath string) error {
	seedPath = strings.TrimSpace(seedPath)
	if seedPath == "" {
		return nil
	}
	raw, err := os.ReadFile(seedPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read seed file %s: %w", seedPath, err)
	}

	var payload SeedPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("parse seed JSON %s: %w", seedPath, err)
	}

	var appCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&appCount); err != nil {
		return fmt.Errorf("count applications: %w", err)
	}
	if appCount == 0 && len(payload.Applications) > 0 {
		if err := insertApplicationsBatch(conn, payload.Applications); err != nil {
			return fmt.Errorf("seed applications: %w", err)
		}
	}

	var histCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM history_events`).Scan(&histCount); err != nil {
		return fmt.Errorf("count history_events: %w", err)
	}
	if histCount == 0 && len(payload.HistoryEvents) > 0 {
		if err := insertHistoryBatch(conn, payload.HistoryEvents); err != nil {
			return fmt.Errorf("seed history_events: %w", err)
		}
	}

	return nil
}

func insertApplicationsBatch(conn *sql.DB, apps []Application) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO applications (
			company, role, current_status, first_contact_date, latest_update_date,
			days_since_update, channel_or_ats, email_used, language, is_labeled,
			thread_count, message_count, contact_or_sender, latest_subject, notes, gmail_link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, a := range apps {
		status := a.CurrentStatus
		if status == "" {
			status = "Applied"
		}
		lang := a.Language
		if lang == "" {
			lang = "EN"
		}
		threads := a.ThreadCount
		if threads <= 0 {
			threads = 1
		}
		msgs := a.MessageCount
		if msgs <= 0 {
			msgs = 1
		}
		if _, err := stmt.Exec(
			strings.TrimSpace(a.Company), strings.TrimSpace(a.Role), status,
			strings.TrimSpace(a.FirstContactDate), strings.TrimSpace(a.LatestUpdateDate),
			a.DaysSinceUpdate, strings.TrimSpace(a.ChannelOrATS), strings.TrimSpace(a.EmailUsed),
			lang, strings.TrimSpace(a.IsLabeled), threads, msgs,
			strings.TrimSpace(a.ContactOrSender), strings.TrimSpace(a.LatestSubject),
			strings.TrimSpace(a.Notes), strings.TrimSpace(a.GmailLink),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertHistoryBatch(conn *sql.DB, events []HistoryEvent) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO history_events (
			period_number, active_job_hunt_period, career_transition, exit_context,
			date, year_month, direction, company_or_sender, sender_email,
			subject, email_category, message_count, gmail_label, gmail_link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, e := range events {
		msgs := e.MessageCount
		if msgs <= 0 {
			msgs = 1
		}
		if _, err := stmt.Exec(
			e.PeriodNumber, strings.TrimSpace(e.ActiveJobHuntPeriod),
			strings.TrimSpace(e.CareerTransition), strings.TrimSpace(e.ExitContext),
			strings.TrimSpace(e.Date), strings.TrimSpace(e.YearMonth),
			strings.TrimSpace(e.Direction), strings.TrimSpace(e.CompanyOrSender),
			strings.TrimSpace(e.SenderEmail), strings.TrimSpace(e.Subject),
			strings.TrimSpace(e.EmailCategory), msgs,
			strings.TrimSpace(e.GmailLabel), strings.TrimSpace(e.GmailLink),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveOAuthToken stores or updates a serialized OAuth2 token for the given provider.
func SaveOAuthToken(conn *sql.DB, provider, tokenJSON string) error {
	_, err := conn.Exec(`
		INSERT INTO oauth_tokens (provider, token_json, updated_at)
		VALUES (?, ?, datetime('now'))
		ON CONFLICT(provider) DO UPDATE SET
			token_json = excluded.token_json,
			updated_at = datetime('now')
	`, provider, tokenJSON)
	return err
}

// LoadOAuthToken retrieves the serialized OAuth2 token for the given provider.
func LoadOAuthToken(conn *sql.DB, provider string) (string, error) {
	var tokenJSON string
	err := conn.QueryRow(`SELECT token_json FROM oauth_tokens WHERE provider = ?`, provider).Scan(&tokenJSON)
	return tokenJSON, err
}

// RecordApplicationThread associates a canonical Gmail thread key ("thread-f:<decimal>")
// with an application ID so multi-thread applications remember every merged thread across syncs.
func RecordApplicationThread(conn *sql.DB, threadKey string, appID int64, msgCount int) error {
	key := gmailutil.CanonicalThreadKey(threadKey)
	if !strings.HasPrefix(key, "thread-f:") || appID <= 0 {
		return nil
	}
	if msgCount <= 0 {
		msgCount = 1
	}
	_, err := conn.Exec(`
		INSERT INTO application_threads (thread_key, application_id, message_count, updated_at)
		VALUES (?, ?, ?, datetime('now'))
		ON CONFLICT(thread_key) DO UPDATE SET
			application_id = excluded.application_id,
			message_count = MAX(application_threads.message_count, excluded.message_count),
			updated_at = datetime('now')
	`, key, appID, msgCount)
	return err
}

// LoadThreadMap returns a map from canonical thread_key ("thread-f:<decimal>") to application_id.
func LoadThreadMap(conn *sql.DB) (map[string]int64, error) {
	out := make(map[string]int64)
	rows, err := conn.Query(`SELECT thread_key, application_id FROM application_threads`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var id int64
		if err := rows.Scan(&k, &id); err == nil && k != "" && id > 0 {
			out[k] = id
		}
	}
	return out, nil
}

// RepairAndDeduplicate reconciles duplicate application rows that share the same
// canonical Gmail thread ID (e.g. hexadecimal API links vs decimal Web UI thread-f links)
// and removes untouched self-authored sync artifacts matching the configured candidate Identity.
func RepairAndDeduplicate(conn *sql.DB, id gmailutil.Identity) (int, error) {
	tx, err := conn.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`
		SELECT id, company, role, current_status, first_contact_date, latest_update_date,
			channel_or_ats, email_used, language, thread_count, message_count,
			contact_or_sender, latest_subject, notes, gmail_link
		FROM applications ORDER BY id ASC
	`)
	if err != nil {
		return 0, err
	}

	var all []Application
	for rows.Next() {
		var a Application
		if err := rows.Scan(
			&a.ID, &a.Company, &a.Role, &a.CurrentStatus, &a.FirstContactDate, &a.LatestUpdateDate,
			&a.ChannelOrATS, &a.EmailUsed, &a.Language, &a.ThreadCount, &a.MessageCount,
			&a.ContactOrSender, &a.LatestSubject, &a.Notes, &a.GmailLink,
		); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, a)
	}
	rows.Close()

	removed := 0
	deletedIDs := make(map[int64]bool)

	// Pass 1: Group rows by canonical Gmail thread key ("thread-f:<decimal>").
	byThread := make(map[string][]Application)
	for _, a := range all {
		key := gmailutil.CanonicalThreadKey(a.GmailLink)
		if strings.HasPrefix(key, "thread-f:") {
			byThread[key] = append(byThread[key], a)
		}
	}

	for key, group := range byThread {
		if len(group) < 2 {
			continue
		}
		keepIdx := 0
		for i, cand := range group {
			if isBetterCanonical(cand, group[keepIdx], id) {
				keepIdx = i
			}
		}
		keep := group[keepIdx]
		keep.GmailLink = gmailutil.CanonicalGmailLink(key, keep.EmailUsed)

		for i, other := range group {
			if i == keepIdx {
				continue
			}
			if other.MessageCount > keep.MessageCount {
				keep.MessageCount = other.MessageCount
				if other.LatestUpdateDate > keep.LatestUpdateDate {
					keep.LatestUpdateDate = other.LatestUpdateDate
				}
			} else if other.ChannelOrATS != "Gmail Sync" && other.LatestUpdateDate > keep.LatestUpdateDate {
				keep.LatestUpdateDate = other.LatestUpdateDate
			}
			if other.FirstContactDate != "" && (keep.FirstContactDate == "" || (other.ChannelOrATS != "Gmail Sync" && other.FirstContactDate < keep.FirstContactDate)) {
				keep.FirstContactDate = other.FirstContactDate
			}
			if keep.Role == "" && other.Role != "" {
				keep.Role = other.Role
			}
			if other.Notes != "" && other.Notes != "Imported from Gmail" && other.Notes != keep.Notes {
				if keep.Notes == "" || keep.Notes == "Imported from Gmail" {
					keep.Notes = other.Notes
				} else {
					keep.Notes += "\n" + other.Notes
				}
			}

			if _, err := tx.Exec(`DELETE FROM applications WHERE id = ?`, other.ID); err != nil {
				return removed, err
			}
			deletedIDs[other.ID] = true
			removed++
		}

		if _, err := tx.Exec(`
			UPDATE applications SET
				role = ?, first_contact_date = ?, latest_update_date = ?,
				message_count = ?, notes = ?, gmail_link = ?, updated_at = datetime('now')
			WHERE id = ?`,
			keep.Role, keep.FirstContactDate, keep.LatestUpdateDate,
			keep.MessageCount, keep.Notes, keep.GmailLink, keep.ID,
		); err != nil {
			return removed, err
		}
	}

	byNormSubject := make(map[string][]Application)
	for _, a := range all {
		if deletedIDs[a.ID] || a.ChannelOrATS == "Gmail Sync" || id.IsSelf(a.Company) {
			continue
		}
		if ns := normalizeSubject(a.LatestSubject); ns != "" {
			byNormSubject[ns] = append(byNormSubject[ns], a)
		}
	}

	// Pass 2: Remove untouched self-authored sync artifacts created on outbound threads.
	for _, a := range all {
		if deletedIDs[a.ID] {
			continue
		}
		if a.ChannelOrATS == "Gmail Sync" && a.Notes == "Imported from Gmail" && id.IsSelf(a.Company) {
			ns := normalizeSubject(a.LatestSubject)
			if matches := byNormSubject[ns]; len(matches) == 1 && strings.Contains(matches[0].GmailLink, "thread-a:") {
				canonLink := gmailutil.CanonicalGmailLink(a.GmailLink, matches[0].EmailUsed)
				if strings.Contains(canonLink, "thread-f:") {
					_, _ = tx.Exec(`UPDATE applications SET gmail_link = ?, updated_at = datetime('now') WHERE id = ?`, canonLink, matches[0].ID)
				}
			}
			if _, err := tx.Exec(`DELETE FROM applications WHERE id = ?`, a.ID); err != nil {
				return removed, err
			}
			deletedIDs[a.ID] = true
			removed++
		}
	}

	// Pass 3: Reconcile cross-thread duplicates for the same normalized company key
	// when one record is in a Draft/Sign-in state or was auto-created by Gmail sync
	// without a conflicting role.
	byComp := make(map[string][]Application)
	for _, a := range all {
		if deletedIDs[a.ID] || id.IsSelf(a.Company) {
			continue
		}
		if ck := gmailutil.NormalizeCompanyKey(a.Company); ck != "" && ck != "unknown" {
			byComp[ck] = append(byComp[ck], a)
		}
	}

	for _, group := range byComp {
		if len(group) != 2 {
			continue
		}
		a, b := group[0], group[1]
		if !shouldAutoMergeSameCompany(a, b) {
			continue
		}
		keep, other := pickBetterCompanyRecord(a, b)

		mergedStatus := gmailutil.MergeStatus(keep.CurrentStatus, other.CurrentStatus)
		mergedRole := gmailutil.CleanMergedRole(keep.Role, other.Role, mergedStatus)
		firstDate := keep.FirstContactDate
		if other.FirstContactDate != "" && (firstDate == "" || other.FirstContactDate < firstDate) {
			firstDate = other.FirstContactDate
		}
		lastDate := keep.LatestUpdateDate
		latestSubj := keep.LatestSubject
		gmailLink := keep.GmailLink
		// Only replace subject/link when the merged record is strictly newer or advances status
		// (prevents an older confirmation thread from overwriting a newer rejection thread).
		if other.LatestUpdateDate > lastDate || (other.LatestUpdateDate == lastDate && mergedStatus != keep.CurrentStatus) {
			if other.LatestUpdateDate != "" {
				lastDate = other.LatestUpdateDate
			}
			if other.LatestSubject != "" {
				latestSubj = other.LatestSubject
			}
			if other.GmailLink != "" {
				gmailLink = other.GmailLink
			}
		}
		notes := keep.Notes
		if strings.Contains(strings.ToLower(keep.CurrentStatus), "draft") && mergedStatus != keep.CurrentStatus {
			if other.Notes != "" && other.Notes != "Synced from Gmail" && other.Notes != "Imported from Gmail" {
				notes = other.Notes
			} else {
				notes = "Application confirmed"
			}
		} else if other.Notes != "" && other.Notes != "Synced from Gmail" && other.Notes != "Imported from Gmail" && other.Notes != notes {
			if notes == "" || notes == "Awaiting response" || notes == "Synced from Gmail" {
				notes = other.Notes
			} else {
				notes += "; " + other.Notes
			}
		}

		// When merging a 1-thread sync artifact into an already multi-thread record (e.g. thread_count=2
		// from seed data whose earlier thread wasn't linked yet), avoid inflating thread_count past the real count.
		newThreads := keep.ThreadCount + other.ThreadCount
		if keep.ThreadCount >= 2 && (other.Notes == "Synced from Gmail" || other.ChannelOrATS == "Gmail Sync") && other.LatestUpdateDate <= keep.LatestUpdateDate {
			newThreads = keep.ThreadCount
		}
		newMsgs := keep.MessageCount + other.MessageCount
		if keep.ThreadCount >= 2 && (other.Notes == "Synced from Gmail" || other.ChannelOrATS == "Gmail Sync") && other.LatestUpdateDate <= keep.LatestUpdateDate {
			if keep.MessageCount >= other.MessageCount {
				newMsgs = keep.MessageCount
			}
		}

		if _, err := tx.Exec(`DELETE FROM applications WHERE id = ?`, other.ID); err != nil {
			return removed, err
		}
		if _, err := tx.Exec(`
			UPDATE applications SET
				company = ?, role = ?, current_status = ?, first_contact_date = ?, latest_update_date = ?,
				thread_count = ?, message_count = ?, latest_subject = ?, notes = ?,
				gmail_link = ?, updated_at = datetime('now')
			WHERE id = ?`,
			keep.Company, mergedRole, mergedStatus, firstDate, lastDate,
			newThreads, newMsgs,
			latestSubj, notes, gmailLink, keep.ID,
		); err != nil {
			return removed, err
		}
		recordTxThread(tx, keep.GmailLink, keep.ID, keep.MessageCount)
		recordTxThread(tx, other.GmailLink, keep.ID, other.MessageCount)
		deletedIDs[other.ID] = true
		removed++
	}

	// Ensure every surviving application's primary gmail_link is indexed in application_threads,
	// and purge stale references to deleted application IDs.
	_, _ = tx.Exec(`DELETE FROM application_threads WHERE application_id NOT IN (SELECT id FROM applications)`)
	for _, a := range all {
		if !deletedIDs[a.ID] {
			recordTxThread(tx, a.GmailLink, a.ID, a.MessageCount)
		}
	}

	if err := tx.Commit(); err != nil {
		return removed, err
	}
	return removed, nil
}

func recordTxThread(tx *sql.Tx, linkOrKey string, appID int64, msgCount int) {
	key := gmailutil.CanonicalThreadKey(linkOrKey)
	if !strings.HasPrefix(key, "thread-f:") || appID <= 0 {
		return
	}
	if msgCount <= 0 {
		msgCount = 1
	}
	_, _ = tx.Exec(`
		INSERT INTO application_threads (thread_key, application_id, message_count, updated_at)
		VALUES (?, ?, ?, datetime('now'))
		ON CONFLICT(thread_key) DO UPDATE SET
			application_id = excluded.application_id,
			message_count = MAX(application_threads.message_count, excluded.message_count),
			updated_at = datetime('now')
	`, key, appID, msgCount)
}

func pickBetterCompanyRecord(a, b Application) (Application, Application) {
	hasPossessive := func(s string) bool {
		sl := strings.ToLower(strings.TrimSpace(s))
		return strings.HasSuffix(sl, "'s") || strings.HasSuffix(sl, "’s")
	}
	isSync := func(x Application) bool {
		return x.ChannelOrATS == "Gmail Sync" || x.Notes == "Synced from Gmail" || x.Notes == "Imported from Gmail"
	}
	if hasPossessive(a.Company) != hasPossessive(b.Company) {
		if hasPossessive(a.Company) {
			return b, a
		}
		return a, b
	}
	if isSync(a) != isSync(b) {
		if isSync(a) {
			return b, a
		}
		return a, b
	}
	if len(b.Company) > len(a.Company) {
		return b, a
	}
	return a, b
}

func shouldAutoMergeSameCompany(a, b Application) bool {
	isDraft := func(s string) bool {
		sl := strings.ToLower(s)
		return strings.Contains(sl, "draft") || strings.Contains(sl, "sign-in")
	}
	isSyncCreated := func(x Application) bool {
		return x.ChannelOrATS == "Gmail Sync" || x.Notes == "Synced from Gmail" || x.Notes == "Imported from Gmail"
	}
	if isDraft(a.CurrentStatus) || isDraft(b.CurrentStatus) {
		return true
	}
	if isSyncCreated(a) || isSyncCreated(b) {
		ra := strings.ToLower(gmailutil.CleanMergedRole(a.Role, "", "Applied"))
		rb := strings.ToLower(gmailutil.CleanMergedRole(b.Role, "", "Applied"))
		return ra == "" || rb == "" || ra == rb
	}
	return false
}

func isBetterCanonical(cand, curr Application, id gmailutil.Identity) bool {
	candScore := canonicalScore(cand, id)
	currScore := canonicalScore(curr, id)
	if candScore != currScore {
		return candScore > currScore
	}
	return cand.ID < curr.ID
}

func canonicalScore(a Application, id gmailutil.Identity) int {
	score := 0
	if !id.IsSelf(a.Company) {
		score += 4
	}
	if a.ChannelOrATS != "Gmail Sync" {
		score += 2
	}
	if a.Role != "" {
		score += 1
	}
	return score
}

func normalizeSubject(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for strings.HasPrefix(s, "re:") || strings.HasPrefix(s, "fw:") || strings.HasPrefix(s, "fwd:") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		}
	}
	return s
}
