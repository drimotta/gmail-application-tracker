package gmailutil

import "testing"

func testIdentity() Identity {
	return Identity{
		Name:   "Jane Doe",
		Emails: []string{"jane@example.com", "jane.dev@example.org"},
	}
}

// TestCanonicalThreadKey verifies that Gmail Web UI decimal thread-f links
// and Gmail REST API hexadecimal thread IDs normalize to the exact same key.
func TestCanonicalThreadKey(t *testing.T) {
	// 0x1950a1b2c3d4e5f6 == 1824135638246811126
	webLink := "https://mail.google.com/mail/?authuser=jane@example.com#all/thread-f:1824135638246811126"
	apiHexLink := "https://mail.google.com/mail/?authuser=jane@example.com#all/1950a1b2c3d4e5f6"
	rawHexID := "1950a1b2c3d4e5f6"

	want := "thread-f:1824135638246811126"
	if got := CanonicalThreadKey(webLink); got != want {
		t.Fatalf("CanonicalThreadKey(webLink) = %q, want %q", got, want)
	}
	if got := CanonicalThreadKey(apiHexLink); got != want {
		t.Fatalf("CanonicalThreadKey(apiHexLink) = %q, want %q", got, want)
	}
	if got := CanonicalThreadKey(rawHexID); got != want {
		t.Fatalf("CanonicalThreadKey(rawHexID) = %q, want %q", got, want)
	}

	sentLink := "https://mail.google.com/mail/?authuser=jane@example.com#all/thread-a:r-1234567890"
	if got := CanonicalThreadKey(sentLink); got != "thread-a:r-1234567890" {
		t.Fatalf("CanonicalThreadKey(sentLink) = %q", got)
	}
}

// TestParseThreadMetadata_OutboundDirectEmail ensures emails sent by the candidate
// extract the recipient's company and email from the To header instead of marking
// the candidate's own name as the company.
func TestParseThreadMetadata_OutboundDirectEmail(t *testing.T) {
	id := testIdentity()
	msgs := []MessageMeta{
		{
			From:         `"Jane Doe" <jane@example.com>`,
			To:           `jobs@acme.io`,
			Subject:      `Backend Engineer Application`,
			InternalDate: 1765238400000,
		},
	}

	parsed := ParseThreadMetadata(msgs, id)
	if id.IsSelf(parsed.Company) {
		t.Fatalf("expected recipient company, got self identity %q", parsed.Company)
	}
	if parsed.Company != "ACME" {
		t.Fatalf("expected company ACME, got %q", parsed.Company)
	}
	if parsed.ContactEmail != "jobs@acme.io" {
		t.Fatalf("expected contact jobs@acme.io, got %q", parsed.ContactEmail)
	}
	if parsed.EmailUsed != "jane@example.com" {
		t.Fatalf("expected EmailUsed jane@example.com, got %q", parsed.EmailUsed)
	}
	if parsed.ChannelOrATS != "Direct Email" {
		t.Fatalf("expected ChannelOrATS Direct Email, got %q", parsed.ChannelOrATS)
	}
}

// TestParseThreadMetadata_RepliedLast ensures threads where the candidate sent the
// latest reply still resolve the company from the external counterparty.
func TestParseThreadMetadata_RepliedLast(t *testing.T) {
	id := testIdentity()
	msgs := []MessageMeta{
		{
			From:         `"Northwind Systems" <northwind-jobs@m.personio.com>`,
			To:           `jane@example.com`,
			Subject:      `Your application as Senior Go Developer`,
			InternalDate: 1765300000000,
		},
		{
			From:         `"Jane Doe" <jane@example.com>`,
			To:           `"Northwind Systems" <northwind-jobs@m.personio.com>`,
			Subject:      `Re: Your application as Senior Go Developer`,
			InternalDate: 1765303600000,
		},
	}

	parsed := ParseThreadMetadata(msgs, id)
	if parsed.Company != "Northwind Systems" {
		t.Fatalf("expected company Northwind Systems, got %q", parsed.Company)
	}
	if parsed.ContactEmail != "northwind-jobs@m.personio.com" {
		t.Fatalf("expected Personio sender email, got %q", parsed.ContactEmail)
	}
	if parsed.ChannelOrATS != "Personio" {
		t.Fatalf("expected ChannelOrATS Personio, got %q", parsed.ChannelOrATS)
	}
}

// TestParseThreadMetadata_ATSSubjects ensures generic ATS senders (Ashby, LinkedIn, Greenhouse)
// extract the actual company name from the subject or display name.
func TestParseThreadMetadata_ATSSubjects(t *testing.T) {
	id := testIdentity()
	cases := []struct {
		name        string
		msg         MessageMeta
		wantCompany string
		wantATS     string
	}{
		{
			name: "Ashby no-reply with subject",
			msg: MessageMeta{
				From:    `no-reply@ashbyhq.com`,
				To:      `jane@example.com`,
				Subject: `Your application at Globex Labs`,
			},
			wantCompany: "Globex Labs",
			wantATS:     "Ashby",
		},
		{
			name: "LinkedIn application sent",
			msg: MessageMeta{
				From:    `LinkedIn <jobs-noreply@linkedin.com>`,
				To:      `jane@example.com`,
				Subject: `Jane, your application was sent to Initech.`,
			},
			wantCompany: "Initech",
			wantATS:     "LinkedIn",
		},
		{
			name: "Greenhouse thank you",
			msg: MessageMeta{
				From:    `no-reply@us.greenhouse-mail.io`,
				To:      `jane.dev@example.org`,
				Subject: `Thank you for applying to Contoso Cloud`,
			},
			wantCompany: "Contoso Cloud",
			wantATS:     "Greenhouse",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseThreadMetadata([]MessageMeta{tc.msg}, id)
			if got.Company != tc.wantCompany {
				t.Fatalf("Company = %q, want %q", got.Company, tc.wantCompany)
			}
			if got.ChannelOrATS != tc.wantATS {
				t.Fatalf("ChannelOrATS = %q, want %q", got.ChannelOrATS, tc.wantATS)
			}
		})
	}
}

// TestNormalizeCompanyKey verifies that legal suffixes (GmbH, Inc, B.V.),
// recruiting team suffixes, and "(via ...)" agency annotations normalize to
// the same canonical company key for cross-thread matching.
func TestNormalizeCompanyKey(t *testing.T) {
	pairs := [][2]string{
		{"Northwind GmbH", "northwind"},
		{"Northwind", "northwind"},
		{"Northwind GmbH Recruiting Team", "northwind"},
		{"Contoso's Talent Team", "contoso"},
		{"Contoso’s Hiring Team", "contoso"},
		{"Contoso's", "contoso"},
		{"Contoso.com B.V.", "contoso"},
		{"Globex Health (via TalentHub)", "globex health"},
		{"saas.group", "saas.group"},
	}
	for _, p := range pairs {
		if got := NormalizeCompanyKey(p[0]); got != p[1] {
			t.Fatalf("NormalizeCompanyKey(%q) = %q, want %q", p[0], got, p[1])
		}
	}

	// Also verify ParseThreadMetadata strips possessive "'s Talent Team" from sender display names.
	parsed := ParseThreadMetadata([]MessageMeta{{
		From:    `"Contoso's Talent Team" <hiring.team@contoso.example.com>`,
		To:      `jane@example.com`,
		Subject: `Contoso | We received your application!`,
	}}, testIdentity())
	if parsed.Company != "Contoso" {
		t.Fatalf("expected clean company 'Contoso', got %q", parsed.Company)
	}
}

// TestMergeStatus verifies that follow-up threads advance application lifecycle states
// properly, including advancing pre-submission Draft/Sign-in states to Applied while
// never downgrading a Rejected application back to Applied when an older confirmation thread syncs.
func TestMergeStatus(t *testing.T) {
	cases := []struct {
		oldStatus string
		newStatus string
		want      string
	}{
		{"Draft / Sign-in Link", "Applied", "Applied"},
		{"Applied", "Applied", "Applied"},
		{"Applied", "Applied / Replied", "Applied / Replied"},
		{"Applied / Replied", "Applied", "Applied / Replied"},
		{"Applied", "Interviewing", "Interviewing"},
		{"Interviewing", "Applied", "Interviewing"},
		{"Interviewing", "Rejected", "Rejected"},
		{"Rejected", "Applied", "Rejected"},
		{"Interviewed - Rejected", "Applied", "Interviewed - Rejected"},
	}
	for _, tc := range cases {
		if got := MergeStatus(tc.oldStatus, tc.newStatus); got != tc.want {
			t.Fatalf("MergeStatus(%q, %q) = %q, want %q", tc.oldStatus, tc.newStatus, got, tc.want)
		}
	}
}
