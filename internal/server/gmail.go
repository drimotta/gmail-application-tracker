package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"application-tracker/internal/db"
	"application-tracker/internal/gmailutil"
	"application-tracker/internal/llm"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

func googleOAuthConfig(r *http.Request) *oauth2.Config {
	clientID := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET"))
	if clientID == "" || clientSecret == "" {
		return nil
	}

	redirectURL := strings.TrimSpace(os.Getenv("GOOGLE_REDIRECT_URL"))
	if redirectURL == "" && r != nil && r.Host != "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		redirectURL = fmt.Sprintf("%s://%s/auth/google/callback", scheme, r.Host)
	}

	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		Scopes:       []string{gmail.GmailReadonlyScope},
		Endpoint:     google.Endpoint,
	}
}

// handleGoogleAuth redirects the user to Google's OAuth2 consent screen.
func (s *Server) handleGoogleAuth(w http.ResponseWriter, r *http.Request) {
	cfg := googleOAuthConfig(r)
	if cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET are not configured")
		return
	}

	opts := []oauth2.AuthCodeOption{
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "select_account consent"),
	}
	loginHint := strings.TrimSpace(os.Getenv("GOOGLE_LOGIN_HINT"))
	if loginHint == "" {
		loginHint = gmailutil.IdentityFromEnv().PrimaryEmail()
	}
	if loginHint != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", loginHint))
	}

	url := cfg.AuthCodeURL("state-token", opts...)
	http.Redirect(w, r, url, http.StatusTemporaryRedirect)
}

// handleGoogleCallback exchanges the authorization code for an OAuth2 token and saves it in SQLite.
func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	cfg := googleOAuthConfig(r)
	if cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "Google OAuth is not configured")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		writeError(w, http.StatusBadRequest, "missing code parameter")
		return
	}
	tok, err := cfg.Exchange(r.Context(), code)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("oauth exchange failed: %v", err))
		return
	}
	raw, err := json.Marshal(tok)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := db.SaveOAuthToken(s.db, "google", string(raw)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	http.Redirect(w, r, "/", http.StatusTemporaryRedirect)
}

// handleGmailStatus reports whether Google OAuth and optional vendor-independent LLM
// post-sync reconciliation are configured, along with configured self emails for UI display.
func (s *Server) handleGmailStatus(w http.ResponseWriter, r *http.Request) {
	configured := googleOAuthConfig(r) != nil
	_, err := db.LoadOAuthToken(s.db, "google")
	connected := err == nil

	llmCfg, llmOK := llm.ConfigFromEnv()
	llmLabel := ""
	if llmOK {
		if rec, err := llm.NewReconciler(llmCfg); err == nil {
			llmLabel = rec.ProviderName()
		}
	}

	id := gmailutil.IdentityFromEnv()
	selfEmails := id.Emails
	if selfEmails == nil {
		selfEmails = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"configured":     configured,
		"connected":      connected,
		"llm_configured": llmOK,
		"llm_provider":   llmLabel,
		"self_emails":    selfEmails,
	})
}

// handleGmailSync fetches recent threads matching GMAIL_SYNC_QUERY (or ?q=),
// deterministically reconciles threads against existing canonical thread IDs and outbound contacts,
// and optionally runs a single vendor-independent LLM pass for cross-thread deduplication and classification.
func (s *Server) handleGmailSync(w http.ResponseWriter, r *http.Request) {
	cfg := googleOAuthConfig(r)
	if cfg == nil {
		writeError(w, http.StatusServiceUnavailable, "Google OAuth is not configured")
		return
	}
	rawTok, err := db.LoadOAuthToken(s.db, "google")
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Gmail is not connected yet")
		return
	}
	var tok oauth2.Token
	if err := json.Unmarshal([]byte(rawTok), &tok); err != nil {
		writeError(w, http.StatusInternalServerError, "invalid stored token")
		return
	}

	ctx := r.Context()
	ts := cfg.TokenSource(ctx, &tok)
	srv, err := gmail.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("gmail client: %v", err))
		return
	}

	// Merge env-configured candidate identity with the authenticated Gmail profile address
	// so sent messages are recognized even without explicit USER_EMAILS configuration.
	identity := gmailutil.IdentityFromEnv()
	if prof, err := srv.Users.GetProfile("me").Do(); err == nil && prof.EmailAddress != "" {
		identity = identity.WithEmail(prof.EmailAddress)
	}

	cleaned, _ := db.RepairAndDeduplicate(s.db, identity)

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		query = strings.TrimSpace(os.Getenv("GMAIL_SYNC_QUERY"))
	}
	if query == "" {
		query = "label:job-hunt newer_than:60d"
	}

	listResp, err := srv.Users.Threads.List("me").Q(query).MaxResults(100).Do()
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("gmail list threads: %v", err))
		return
	}

	existingApps, err := s.loadAllApplications()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	byThreadKey := make(map[string]db.Application, len(existingApps))
	byContactAndSubject := make(map[string]db.Application)
	for _, a := range existingApps {
		if k := gmailutil.CanonicalThreadKey(a.GmailLink); strings.HasPrefix(k, "thread-f:") {
			byThreadKey[k] = a
		}
		if a.ContactOrSender != "" && a.LatestSubject != "" {
			csKey := strings.ToLower(strings.TrimSpace(a.ContactOrSender)) + "|" + normalizeSubj(a.LatestSubject)
			byContactAndSubject[csKey] = a
		}
	}

	type pendingThread struct {
		threadKey string
		canonLink string
		parsed    gmailutil.ParsedThread
		candidate llm.CandidateThread
	}

	var pending []pendingThread
	updated := 0

	for _, th := range listResp.Threads {
		tKey := gmailutil.CanonicalThreadKey(th.Id)

		full, err := srv.Users.Threads.Get("me", th.Id).
			Format("metadata").
			MetadataHeaders("Subject", "From", "To", "Reply-To", "Date").
			Do()
		if err != nil || len(full.Messages) == 0 {
			continue
		}

		msgs := make([]gmailutil.MessageMeta, 0, len(full.Messages))
		var firstFrom, firstTo string
		for i, m := range full.Messages {
			mm := gmailutil.MessageMeta{
				Snippet:      m.Snippet,
				InternalDate: m.InternalDate,
			}
			for _, h := range m.Payload.Headers {
				switch strings.ToLower(h.Name) {
				case "subject":
					mm.Subject = h.Value
				case "from":
					mm.From = h.Value
				case "to":
					mm.To = h.Value
				case "reply-to":
					mm.ReplyTo = h.Value
				}
			}
			if i == 0 {
				firstFrom, firstTo = mm.From, mm.To
			}
			msgs = append(msgs, mm)
		}

		parsed := gmailutil.ParseThreadMetadata(msgs, identity)
		canonLink := gmailutil.CanonicalGmailLink(tKey, parsed.EmailUsed)

		// 1. Exact canonical thread-ID match (hex <-> thread-f:<decimal>).
		if ex, ok := byThreadKey[tKey]; ok {
			if parsed.MessageCount > ex.MessageCount || ex.GmailLink != canonLink {
				newDate := ex.LatestUpdateDate
				if parsed.LatestUpdateDate > newDate {
					newDate = parsed.LatestUpdateDate
				}
				_, _ = s.db.Exec(`
					UPDATE applications SET
						message_count = ?, latest_update_date = ?, latest_subject = ?,
						gmail_link = ?, updated_at = datetime('now')
					WHERE id = ?`,
					maxInt(ex.MessageCount, parsed.MessageCount), newDate, parsed.LatestSubject, canonLink, ex.ID,
				)
				updated++
			}
			continue
		}

		// 2. Sent-only (thread-a:) deterministic match by external counterparty email + subject.
		if parsed.ContactEmail != "" && parsed.LatestSubject != "" {
			csKey := strings.ToLower(parsed.ContactEmail) + "|" + normalizeSubj(parsed.LatestSubject)
			if ex, ok := byContactAndSubject[csKey]; ok {
				_, _ = s.db.Exec(`
					UPDATE applications SET
						message_count = ?, latest_update_date = ?,
						gmail_link = ?, updated_at = datetime('now')
					WHERE id = ?`,
					maxInt(ex.MessageCount, parsed.MessageCount), parsed.LatestUpdateDate, canonLink, ex.ID,
				)
				byThreadKey[tKey] = ex
				updated++
				continue
			}
		}

		// 3. Unmatched thread: queue for optional LLM reconciliation + insertion.
		lastMsg := msgs[len(msgs)-1]
		candFrom := lastMsg.From
		if identity.IsSelf(candFrom) && firstFrom != "" && !identity.IsSelf(firstFrom) {
			candFrom = firstFrom
		}
		candTo := lastMsg.To
		if identity.IsSelf(candTo) && firstTo != "" && !identity.IsSelf(firstTo) {
			candTo = firstTo
		}

		pending = append(pending, pendingThread{
			threadKey: tKey,
			canonLink: canonLink,
			parsed:    parsed,
			candidate: llm.CandidateThread{
				ThreadKey:    tKey,
				From:         candFrom,
				To:           candTo,
				Subject:      parsed.LatestSubject,
				Snippet:      parsed.LatestSnippet,
				FirstDate:    parsed.FirstContactDate,
				LastDate:     parsed.LatestUpdateDate,
				MessageCount: parsed.MessageCount,
			},
		})
	}

	var decisions map[string]llm.ThreadDecision
	if len(pending) > 0 {
		if llmCfg, ok := llm.ConfigFromEnv(); ok {
			llmCfg.CandidateName = identity.Name
			llmCfg.CandidateEmails = identity.Emails
			if rec, err := llm.NewReconciler(llmCfg); err == nil {
				summaries := make([]llm.ExistingAppSummary, 0, len(existingApps))
				for _, a := range existingApps {
					summaries = append(summaries, llm.ExistingAppSummary{
						ID:            a.ID,
						Company:       a.Company,
						Role:          a.Role,
						CurrentStatus: a.CurrentStatus,
						ChannelOrATS:  a.ChannelOrATS,
						ContactEmail:  a.ContactOrSender,
						LatestSubject: a.LatestSubject,
					})
				}
				cands := make([]llm.CandidateThread, 0, len(pending))
				for _, p := range pending {
					cands = append(cands, p.candidate)
				}
				if res, err := rec.ReconcileThreads(context.Background(), summaries, cands); err != nil {
					log.Printf("warning: LLM thread reconciliation failed (falling back to deterministic parser): %v", err)
				} else {
					decisions = res
				}
			}
		}
	}

	added := 0
	mergedByLLM := 0
	byID := make(map[int64]db.Application, len(existingApps))
	for _, a := range existingApps {
		byID[a.ID] = a
	}

	for _, p := range pending {
		company := p.parsed.Company
		role := ""
		status := "Applied"
		channel := p.parsed.ChannelOrATS
		lang := "EN"
		notes := "Synced from Gmail"
		var matchedID int64

		if d, ok := decisions[p.threadKey]; ok {
			matchedID = d.MatchedApplicationID
			if d.Company != "" && !identity.IsSelf(d.Company) {
				company = d.Company
			}
			if d.Role != "" {
				role = d.Role
			}
			if d.CurrentStatus != "" {
				status = d.CurrentStatus
			}
			if d.ChannelOrATS != "" {
				channel = d.ChannelOrATS
			}
			if d.Language != "" {
				lang = d.Language
			}
			if d.Notes != "" {
				notes = d.Notes
			}
		}

		// Hard invariant: never store the candidate's own name/email as the hiring company.
		if identity.IsSelf(company) {
			company = p.parsed.Company
			if identity.IsSelf(company) || company == "" {
				company = "Unknown"
			}
		}

		if matchedID > 0 {
			if ex, exists := byID[matchedID]; exists {
				newDate := ex.LatestUpdateDate
				if p.parsed.LatestUpdateDate > newDate {
					newDate = p.parsed.LatestUpdateDate
				}
				newRole := ex.Role
				if newRole == "" && role != "" {
					newRole = role
				}
				newStatus := ex.CurrentStatus
				if status != "" && status != "Applied" {
					newStatus = status
				}
				newNotes := ex.Notes
				if notes != "" && notes != "Synced from Gmail" && !strings.Contains(newNotes, notes) {
					if newNotes == "" || newNotes == "Awaiting response" {
						newNotes = notes
					} else {
						newNotes += "; " + notes
					}
				}
				_, err := s.db.Exec(`
					UPDATE applications SET
						role = ?, current_status = ?, latest_update_date = ?,
						thread_count = thread_count + 1, message_count = message_count + ?,
						latest_subject = ?, notes = ?, gmail_link = ?, updated_at = datetime('now')
					WHERE id = ?`,
					newRole, newStatus, newDate, p.parsed.MessageCount,
					p.parsed.LatestSubject, newNotes, p.canonLink, ex.ID,
				)
				if err == nil {
					mergedByLLM++
					continue
				}
			}
		}

		contact := p.parsed.ContactEmail
		if contact == "" {
			contact = p.parsed.ContactDisplay
		}

		res, err := s.db.Exec(`
			INSERT INTO applications (
				company, role, current_status, first_contact_date, latest_update_date,
				channel_or_ats, email_used, language, thread_count, message_count,
				contact_or_sender, latest_subject, notes, gmail_link
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?)`,
			company, role, status, p.parsed.FirstContactDate, p.parsed.LatestUpdateDate,
			channel, p.parsed.EmailUsed, lang, p.parsed.MessageCount,
			contact, p.parsed.LatestSubject, notes, p.canonLink,
		)
		if err == nil {
			added++
			newID, _ := res.LastInsertId()
			newApp := db.Application{ID: newID, Company: company, Role: role, CurrentStatus: status}
			byID[newID] = newApp
			existingApps = append(existingApps, newApp)
		}
	}

	if newTok, err := ts.Token(); err == nil {
		if raw, err := json.Marshal(newTok); err == nil {
			_ = db.SaveOAuthToken(s.db, "google", string(raw))
		}
	}

	writeJSON(w, http.StatusOK, map[string]int{
		"checked": len(listResp.Threads),
		"added":   added,
		"updated": updated,
		"merged":  mergedByLLM + cleaned,
	})
}

func (s *Server) loadAllApplications() ([]db.Application, error) {
	rows, err := s.db.Query(`
		SELECT id, company, role, current_status, first_contact_date, latest_update_date,
			channel_or_ats, email_used, language, thread_count, message_count,
			contact_or_sender, latest_subject, notes, gmail_link
		FROM applications ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []db.Application
	for rows.Next() {
		var a db.Application
		if err := rows.Scan(
			&a.ID, &a.Company, &a.Role, &a.CurrentStatus, &a.FirstContactDate, &a.LatestUpdateDate,
			&a.ChannelOrATS, &a.EmailUsed, &a.Language, &a.ThreadCount, &a.MessageCount,
			&a.ContactOrSender, &a.LatestSubject, &a.Notes, &a.GmailLink,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func normalizeSubj(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for strings.HasPrefix(s, "re:") || strings.HasPrefix(s, "fw:") || strings.HasPrefix(s, "fwd:") {
		if idx := strings.Index(s, ":"); idx >= 0 {
			s = strings.TrimSpace(s[idx+1:])
		}
	}
	return s
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
