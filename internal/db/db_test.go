package db

import (
	"testing"

	"application-tracker/internal/gmailutil"
)

// TestOpenAndSeedFromJSONIfEmpty verifies idempotent JSON seeding from the sample seed file.
func TestOpenAndSeedFromJSONIfEmpty(t *testing.T) {
	conn, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer conn.Close()

	if err := SeedFromJSONIfEmpty(conn, "../../examples/seed.example.json"); err != nil {
		t.Fatalf("SeedFromJSONIfEmpty failed: %v", err)
	}

	var appCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&appCount); err != nil {
		t.Fatalf("count applications: %v", err)
	}
	if appCount != 2 {
		t.Fatalf("expected 2 seeded applications, got %d", appCount)
	}

	var histCount int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM history_events`).Scan(&histCount); err != nil {
		t.Fatalf("count history_events: %v", err)
	}
	if histCount != 1 {
		t.Fatalf("expected 1 seeded history_event, got %d", histCount)
	}

	// Second call must be idempotent.
	if err := SeedFromJSONIfEmpty(conn, "../../examples/seed.example.json"); err != nil {
		t.Fatalf("second SeedFromJSONIfEmpty failed: %v", err)
	}
	var appCountAfter int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&appCountAfter)
	if appCountAfter != appCount {
		t.Fatalf("expected idempotent seed (%d), got %d", appCount, appCountAfter)
	}
}

// TestRepairAndDeduplicate verifies that hex-link duplicates from Gmail API syncs
// are merged into their matching decimal thread-f rows, and untouched self-authored
// sync artifacts are removed cleanly.
func TestRepairAndDeduplicate(t *testing.T) {
	conn, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer conn.Close()

	id := gmailutil.Identity{
		Name:   "Jane Doe",
		Emails: []string{"jane@example.com"},
	}

	// 1824135638246811126 == 0x1950a1b2c3d4e5f6
	_, err = conn.Exec(`
		INSERT INTO applications (
			company, role, current_status, first_contact_date, latest_update_date,
			channel_or_ats, email_used, language, thread_count, message_count,
			contact_or_sender, latest_subject, notes, gmail_link
		) VALUES (
			'Globex Labs', 'Software Engineer', 'Applied', '2026-12-10', '2026-12-10',
			'Ashby', 'jane@example.com', 'EN', 1, 1,
			'no-reply@ashbyhq.com', 'Your application at Globex Labs', 'Awaiting response',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:1824135638246811126'
		),
		(
			'no-reply@ashbyhq.com', '', 'Applied', '2026-12-10', '2026-12-11',
			'Gmail Sync', 'jane@example.com', 'EN', 1, 3,
			'no-reply@ashbyhq.com', 'Re: Your application at Globex Labs', 'Imported from Gmail',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/1950a1b2c3d4e5f6'
		),
		(
			'ACME', 'Backend Engineer', 'Applied', '2026-12-09', '2026-12-09',
			'Direct Email', 'jane@example.com', 'EN', 1, 1,
			'jobs@acme.io', 'Backend Engineer Application', 'Awaiting response',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-a:r123456789'
		),
		(
			'Jane Doe', '', 'Applied', '2026-12-11', '2026-12-11',
			'Gmail Sync', 'jane@example.com', 'EN', 1, 1,
			'Jane Doe <jane@example.com>', 'Backend Engineer Application', 'Imported from Gmail',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/1950ffeeddccbbaa'
		)`)
	if err != nil {
		t.Fatalf("insert test fixtures: %v", err)
	}

	removed, err := RepairAndDeduplicate(conn, id)
	if err != nil {
		t.Fatalf("RepairAndDeduplicate failed: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 duplicate rows removed, got %d", removed)
	}

	var remaining int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&remaining)
	if remaining != 2 {
		t.Fatalf("expected 2 canonical rows remaining, got %d", remaining)
	}

	var msgs int
	var updated string
	_ = conn.QueryRow(`SELECT message_count, latest_update_date FROM applications WHERE company = 'Globex Labs'`).Scan(&msgs, &updated)
	if msgs != 3 || updated != "2026-12-11" {
		t.Fatalf("expected Globex Labs merged message_count=3 and date=2026-12-11, got %d / %s", msgs, updated)
	}

	var selfCount int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM applications WHERE LOWER(company) LIKE '%jane doe%'`).Scan(&selfCount)
	if selfCount != 0 {
		t.Fatalf("expected 0 self-company rows remaining, got %d", selfCount)
	}
}
