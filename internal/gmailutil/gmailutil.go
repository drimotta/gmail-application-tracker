// Package gmailutil normalizes Gmail thread identifiers across Web UI URLs
// and REST API responses, and deterministically extracts counterparty metadata
// from email headers without confusing the user's own sent messages for a company.
package gmailutil

import (
	"fmt"
	"net/mail"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// hexThreadRe matches a 14-to-16-character lowercase hexadecimal Gmail API thread ID.
var hexThreadRe = regexp.MustCompile(`^[0-9a-f]{14,16}$`)

// subjectCompanyPatterns extracts hiring company names from common ATS confirmation subjects.
var subjectCompanyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)thank(?:s| you) for (?:your )?(?:applying|application|interest) (?:to|in|at) ([^!|–—\-\r\n🚀🥔]+)`),
	regexp.MustCompile(`(?i)your application (?:at|to|with|for a position at) ([^!|–—\-\r\n🚀🥔]+)`),
	regexp.MustCompile(`(?i)your application was sent to ([^.!|\r\n]+)`),
	regexp.MustCompile(`(?i)application to ([^!|\r\n]+?) successfully submitted`),
	regexp.MustCompile(`(?i)we (?:have )?received your application (?:for a position at|to) ([^!|\r\n]+)`),
	regexp.MustCompile(`(?i)update on your application for .+ at ([^!|\r\n]+)`),
	regexp.MustCompile(`(?i)^([^|\-–—:]+?)\s*[-|–—]\s*(?:confirmation of application|application received|we received your application)`),
}

// Identity holds the candidate's own display name, email addresses, and preferred
// timezone offset so outbound or replied messages are never mistaken for a company.
type Identity struct {
	Name          string
	Emails        []string
	TZOffsetHours int
}

// IdentityFromEnv builds an Identity from USER_NAME, USER_EMAILS (comma-separated),
// and APP_TZ_OFFSET_HOURS environment variables.
func IdentityFromEnv() Identity {
	var emails []string
	for _, part := range strings.Split(os.Getenv("USER_EMAILS"), ",") {
		e := strings.ToLower(strings.TrimSpace(part))
		if e != "" {
			emails = append(emails, e)
		}
	}
	tzOffset, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("APP_TZ_OFFSET_HOURS")))
	return Identity{
		Name:          strings.TrimSpace(os.Getenv("USER_NAME")),
		Emails:        emails,
		TZOffsetHours: tzOffset,
	}
}

// WithEmail returns a copy of Identity with addr appended if not already present.
// Used during Gmail sync to auto-register the authenticated Gmail account address.
func (id Identity) WithEmail(addr string) Identity {
	addr = strings.ToLower(strings.TrimSpace(addr))
	if addr == "" {
		return id
	}
	for _, existing := range id.Emails {
		if strings.EqualFold(existing, addr) {
			return id
		}
	}
	cp := id
	cp.Emails = append(append([]string(nil), id.Emails...), addr)
	return cp
}

// PrimaryEmail returns the first configured user email, or empty string if none.
func (id Identity) PrimaryEmail() string {
	if len(id.Emails) > 0 {
		return id.Emails[0]
	}
	return ""
}

// IsSelf reports whether a raw email header, address, or company string refers
// to the candidate rather than an external hiring company or recruiter.
func (id Identity) IsSelf(raw string) bool {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if clean == "" {
		return false
	}
	if id.Name != "" && strings.Contains(clean, strings.ToLower(id.Name)) {
		return true
	}
	_, parsedAddr := parseNameAndEmail(raw)
	for _, selfEmail := range id.Emails {
		se := strings.ToLower(strings.TrimSpace(selfEmail))
		if se == "" {
			continue
		}
		if clean == se || parsedAddr == se || strings.Contains(clean, "<"+se+">") {
			return true
		}
	}
	return false
}

// MessageMeta holds the minimal RFC 5322 headers and timestamp of a single Gmail message.
type MessageMeta struct {
	From         string
	To           string
	ReplyTo      string
	Subject      string
	Snippet      string
	InternalDate int64 // Unix milliseconds from Gmail API
}

// ParsedThread represents deterministically extracted fields across an entire email thread.
type ParsedThread struct {
	Company          string
	ContactEmail     string
	ContactDisplay   string
	EmailUsed        string
	ChannelOrATS     string
	LatestSubject    string
	LatestSnippet    string
	FirstContactDate string
	LatestUpdateDate string
	MessageCount     int
}

// CanonicalThreadKey normalizes either a Gmail Web UI link (#all/thread-f:<decimal>,
// #all/<hex>, #all/thread-a:<id>) or a raw Gmail API hexadecimal thread ID into a
// single canonical key ("thread-f:<decimal>" or "thread-a:<id>").
func CanonicalThreadKey(linkOrID string) string {
	s := strings.TrimSpace(linkOrID)
	if s == "" {
		return ""
	}

	// Extract fragment token after the last '/' if a full URL was passed.
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimSpace(s)

	if strings.HasPrefix(s, "thread-f:") {
		decPart := strings.TrimPrefix(s, "thread-f:")
		if _, err := strconv.ParseUint(decPart, 10, 64); err == nil {
			return "thread-f:" + decPart
		}
	}
	if strings.HasPrefix(s, "thread-a:") {
		return s
	}

	// Gmail REST API returns 64-bit thread IDs encoded in lowercase hex, whereas
	// Gmail Web UI URLs encode the exact same 64-bit integer in decimal after
	// "thread-f:". Converting hex -> decimal unifies both formats deterministically.
	lower := strings.ToLower(s)
	if hexThreadRe.MatchString(lower) {
		if val, err := strconv.ParseUint(lower, 16, 64); err == nil {
			return fmt.Sprintf("thread-f:%d", val)
		}
	}

	return s
}

// CanonicalGmailLink formats a raw Gmail API thread ID (hex) or canonical key into
// a consistent Gmail Web UI URL. When authUser is empty, the ?authuser parameter is omitted.
func CanonicalGmailLink(hexOrKey string, authUser string) string {
	key := CanonicalThreadKey(hexOrKey)
	if key == "" {
		return ""
	}
	if strings.TrimSpace(authUser) == "" {
		return fmt.Sprintf("https://mail.google.com/mail/u/0/#all/%s", key)
	}
	return fmt.Sprintf("https://mail.google.com/mail/?authuser=%s#all/%s", strings.TrimSpace(authUser), key)
}

// ParseThreadMetadata inspects all messages in a thread chronologically to identify
// the external hiring company/counterparty, ATS channel, candidate email used, and dates.
func ParseThreadMetadata(msgs []MessageMeta, id Identity) ParsedThread {
	loc := time.FixedZone("local", id.TZOffsetHours*3600)
	today := time.Now().In(loc).Format("2006-01-02")

	out := ParsedThread{
		EmailUsed:        id.PrimaryEmail(),
		ChannelOrATS:     "Direct / Company ATS",
		FirstContactDate: today,
		LatestUpdateDate: today,
		MessageCount:     len(msgs),
	}
	if len(msgs) == 0 {
		out.Company = "Unknown"
		return out
	}

	if msgs[0].InternalDate > 0 {
		out.FirstContactDate = time.UnixMilli(msgs[0].InternalDate).In(loc).Format("2006-01-02")
	}
	last := msgs[len(msgs)-1]
	if last.InternalDate > 0 {
		out.LatestUpdateDate = time.UnixMilli(last.InternalDate).In(loc).Format("2006-01-02")
	}
	out.LatestSubject = strings.TrimSpace(last.Subject)
	out.LatestSnippet = strings.TrimSpace(last.Snippet)

	// Walk all messages to find (1) which candidate address was used, (2) any incoming
	// external sender, and (3) any outbound external recipient when all messages were sent by the user.
	var incomingName, incomingEmail string
	var outboundName, outboundEmail string
	var firstSubject string

	for _, m := range msgs {
		if firstSubject == "" && strings.TrimSpace(m.Subject) != "" {
			firstSubject = strings.TrimSpace(m.Subject)
		}

		fromName, fromEmail := parseNameAndEmail(m.From)
		toName, toEmail := parseNameAndEmail(m.To)
		replyName, replyEmail := parseNameAndEmail(m.ReplyTo)

		if fromEmail != "" && id.IsSelf(fromEmail) {
			out.EmailUsed = fromEmail
			if toEmail != "" && !id.IsSelf(toEmail) && outboundEmail == "" {
				outboundName, outboundEmail = toName, toEmail
			}
		} else if fromEmail != "" {
			// Prefer Reply-To when an ATS sets Reply-To to the actual company recruiter.
			if replyEmail != "" && !id.IsSelf(replyEmail) && !isGenericATSDomain(replyEmail) {
				incomingName, incomingEmail = replyName, replyEmail
			} else {
				incomingName, incomingEmail = fromName, fromEmail
			}
			if toEmail != "" && id.IsSelf(toEmail) {
				out.EmailUsed = toEmail
			}
		}
	}

	isOutboundOnly := incomingEmail == "" && outboundEmail != ""
	if incomingEmail != "" {
		out.ContactEmail = incomingEmail
		out.ContactDisplay = incomingName
	} else if outboundEmail != "" {
		out.ContactEmail = outboundEmail
		out.ContactDisplay = outboundName
	}

	out.ChannelOrATS = detectChannelOrATS(out.ContactEmail, isOutboundOnly)
	out.Company = inferCompanyName(firstSubject, out.LatestSubject, out.ContactDisplay, out.ContactEmail, id)
	return out
}

func parseNameAndEmail(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if addr, err := mail.ParseAddress(raw); err == nil {
		return strings.Trim(addr.Name, `"' `), strings.ToLower(strings.TrimSpace(addr.Address))
	}
	// Fallback for headers with unquoted display-name punctuation.
	if lt := strings.Index(raw, "<"); lt >= 0 {
		if gt := strings.Index(raw[lt:], ">"); gt > 0 {
			name := strings.Trim(raw[:lt], `"' `)
			email := strings.ToLower(strings.TrimSpace(raw[lt+1 : lt+gt]))
			return name, email
		}
	}
	if strings.Contains(raw, "@") && !strings.Contains(raw, " ") {
		return "", strings.ToLower(raw)
	}
	return strings.Trim(raw, `"' `), ""
}

func detectChannelOrATS(email string, outboundOnly bool) string {
	e := strings.ToLower(email)
	switch {
	case outboundOnly:
		return "Direct Email"
	case strings.Contains(e, "ashbyhq.com"):
		return "Ashby"
	case strings.Contains(e, "greenhouse-mail.io") || strings.Contains(e, "greenhouse.io"):
		return "Greenhouse"
	case strings.Contains(e, "linkedin.com"):
		return "LinkedIn"
	case strings.Contains(e, "personio.com") || strings.Contains(e, "personio.de"):
		return "Personio"
	case strings.Contains(e, "lever.co"):
		return "Lever"
	case strings.Contains(e, "workablemail.com"):
		return "Workable"
	case strings.Contains(e, "teamtailor"):
		return "Teamtailor"
	case strings.Contains(e, "recruitee"):
		return "Recruitee"
	case strings.Contains(e, "wellfound.com"):
		return "Wellfound"
	case strings.Contains(e, "join.com"):
		return "JOIN"
	case strings.Contains(e, "gem.com"):
		return "Gem"
	case strings.Contains(e, "rippling.com"):
		return "Rippling"
	default:
		return "Direct / Company ATS"
	}
}

func isGenericATSDomain(email string) bool {
	ats := detectChannelOrATS(email, false)
	return ats != "Direct / Company ATS" && ats != "Direct Email"
}

func inferCompanyName(firstSubject, latestSubject, displayName, email string, id Identity) string {
	// 1. Use non-self, non-ATS display name if present.
	cleanDisplay := cleanCompanyCandidate(displayName)
	if cleanDisplay != "" && !id.IsSelf(cleanDisplay) && !isATSBrandName(cleanDisplay) && !strings.Contains(cleanDisplay, "@") {
		if !isGenericSenderWord(cleanDisplay) {
			return cleanDisplay
		}
	}

	// 2. Extract from common ATS subject patterns ("Thank you for applying to X", etc.).
	for _, subj := range []string{firstSubject, latestSubject} {
		for _, re := range subjectCompanyPatterns {
			if m := re.FindStringSubmatch(subj); len(m) > 1 {
				cand := cleanCompanyCandidate(m[1])
				if cand != "" && !id.IsSelf(cand) {
					return cand
				}
			}
		}
	}

	// 3. Derive from the external email domain (e.g. jobs@acme.io -> ACME, recruiting@northwind.com -> Northwind).
	if at := strings.LastIndex(email, "@"); at >= 0 {
		domain := strings.ToLower(email[at+1:])
		for _, prefix := range []string{"mail.", "jobs.", "careers.", "hire.", "ats.", "m.", "us.", "eu."} {
			domain = strings.TrimPrefix(domain, prefix)
		}
		parts := strings.Split(domain, ".")
		if len(parts) > 0 && parts[0] != "" {
			base := parts[0]
			if len(base) <= 4 {
				return strings.ToUpper(base)
			}
			return strings.ToUpper(base[:1]) + base[1:]
		}
	}

	if cleanDisplay != "" && !id.IsSelf(cleanDisplay) {
		return cleanDisplay
	}
	return "Unknown"
}

func cleanCompanyCandidate(s string) string {
	s = strings.TrimSpace(s)
	for _, suffix := range []string{
		" - Careers", " Careers", " Hiring Team", " Talent Team",
		" Recruiting Team", "'s Talent Team", " Recruiting",
	} {
		if len(s) > len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix) {
			s = strings.TrimSpace(s[:len(s)-len(suffix)])
		}
	}
	return strings.Trim(s, " \t.,!|🚀🥔💌")
}

func isATSBrandName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "linkedin", "ashby", "greenhouse", "lever", "workable", "personio",
		"teamtailor", "wellfound", "join", "gem", "rippling", "coderbyte", "hackerrank":
		return true
	}
	return false
}

func isGenericSenderWord(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "jobs", "careers", "recruiting", "talent", "hr", "no-reply", "noreply", "team":
		return true
	}
	return false
}
