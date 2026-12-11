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

// TestRepairAndDeduplicate_CrossThreadSameCompany verifies that when an application
// starts in a Draft / Sign-in Link state on one thread (e.g. "Northwind GmbH") and a
// confirmation email arrives on a second Gmail thread ("Northwind", status "Applied"),
// RepairAndDeduplicate merges them into a single "Applied" record with thread_count=2.
func TestRepairAndDeduplicate_CrossThreadSameCompany(t *testing.T) {
	conn, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer conn.Close()

	_, err = conn.Exec(`
		INSERT INTO applications (
			company, role, current_status, first_contact_date, latest_update_date,
			channel_or_ats, email_used, language, thread_count, message_count,
			contact_or_sender, latest_subject, notes, gmail_link
		) VALUES (
			'Northwind GmbH', 'Software Engineer (incomplete JOIN sign-in)', 'Draft / Sign-in Link',
			'2026-11-29', '2026-11-29', 'JOIN', 'jane@example.com', 'EN', 1, 1,
			'noreply@join.com', 'Sign in and continue your application to Northwind GmbH',
			'JOIN sign-in link sent to finalize application',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:1111111111111111111'
		),
		(
			'Northwind', 'Software Engineer', 'Applied',
			'2026-12-11', '2026-12-11', 'JOIN', 'jane@example.com', 'EN', 1, 1,
			'no-reply@msg.join.com', 'We received your application for a position at Northwind GmbH',
			'Synced from Gmail',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:2222222222222222222'
		)`)
	if err != nil {
		t.Fatalf("insert fixtures: %v", err)
	}

	removed, err := RepairAndDeduplicate(conn, gmailutil.Identity{})
	if err != nil {
		t.Fatalf("RepairAndDeduplicate failed: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected 1 cross-thread duplicate merged, got %d", removed)
	}

	var company, role, status, firstDate, lastDate string
	var threads int
	err = conn.QueryRow(`
		SELECT company, role, current_status, first_contact_date, latest_update_date, thread_count
		FROM applications`).Scan(&company, &role, &status, &firstDate, &lastDate, &threads)
	if err != nil {
		t.Fatalf("query merged row: %v", err)
	}
	if company != "Northwind GmbH" || status != "Applied" || threads != 2 {
		t.Fatalf("unexpected merged state: company=%q status=%q threads=%d", company, status, threads)
	}
	if role != "Software Engineer" {
		t.Fatalf("expected cleaned role 'Software Engineer', got %q", role)
	}
	if firstDate != "2026-11-29" || lastDate != "2026-12-11" {
		t.Fatalf("expected dates 2026-11-29..2026-12-11, got %s..%s", firstDate, lastDate)
	}

	// Both thread keys must now be registered in application_threads so future syncs skip both.
	var trackedThreads int
	_ = conn.QueryRow(`SELECT COUNT(*) FROM application_threads`).Scan(&trackedThreads)
	if trackedThreads != 2 {
		t.Fatalf("expected 2 tracked thread keys in application_threads, got %d", trackedThreads)
	}
}

// TestRepairAndDeduplicate_PossessiveRejectedSameCompany verifies that when an application
// is already "Rejected" on thread 2 ("Contoso") and its earlier confirmation thread 1 was
// synced as "Contoso's" ("Applied"), RepairAndDeduplicate merges them into "Contoso",
// preserves "Rejected", and registers both thread keys in application_threads.
func TestRepairAndDeduplicate_PossessiveRejectedSameCompany(t *testing.T) {
	conn, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) failed: %v", err)
	}
	defer conn.Close()

	_, err = conn.Exec(`
		INSERT INTO applications (
			company, role, current_status, first_contact_date, latest_update_date,
			channel_or_ats, email_used, language, thread_count, message_count,
			contact_or_sender, latest_subject, notes, gmail_link
		) VALUES (
			'Contoso', 'Platform Engineer - Core', 'Rejected',
			'2026-12-11', '2026-12-11', 'Direct / Company ATS', 'jane@example.com', 'EN', 2, 2,
			'hiring.team@contoso.example.com', 'Contoso | Your Application',
			'Application not moving forward',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:3333333333333333333'
		),
		(
			'Contoso''s', '', 'Applied',
			'2026-12-11', '2026-12-11', 'Direct / Company ATS', 'jane@example.com', 'EN', 1, 1,
			'hiring.team@contoso.example.com', 'Contoso | We received your application!',
			'Synced from Gmail',
			'https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:3333333333333333300'
		)`)
	if err != nil {
		t.Fatalf("insert fixtures: %v", err)
	}

	removed, err := RepairAndDeduplicate(conn, gmailutil.Identity{})
	if err != nil {
		t.Fatalf("RepairAndDeduplicate failed: %v", err)
	}
	if removed != 1 {
		t.Fatalf("expected 1 possessive duplicate merged, got %d", removed)
	}

	var company, status, notes string
	err = conn.QueryRow(`SELECT company, current_status, notes FROM applications`).Scan(&company, &status, &notes)
	if err != nil {
		t.Fatalf("query merged row: %v", err)
	}
	if company != "Contoso" || status != "Rejected" || notes != "Application not moving forward" {
		t.Fatalf("unexpected merged state: company=%q status=%q notes=%q", company, status, notes)
	}
}
