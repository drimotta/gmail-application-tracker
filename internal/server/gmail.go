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

	threadMap, _ := db.LoadThreadMap(s.db)
	byID := make(map[int64]db.Application, len(existingApps))
	byThreadKey := make(map[string]db.Application, len(existingApps))
	byContactAndSubject := make(map[string]db.Application)
	byCompanyKey := make(map[string][]int64)

	for _, a := range existingApps {
		byID[a.ID] = a
		if k := gmailutil.CanonicalThreadKey(a.GmailLink); strings.HasPrefix(k, "thread-f:") {
			byThreadKey[k] = a
		}
		if a.ContactOrSender != "" && a.LatestSubject != "" {
			csKey := strings.ToLower(strings.TrimSpace(a.ContactOrSender)) + "|" + normalizeSubj(a.LatestSubject)
			byContactAndSubject[csKey] = a
		}
		if ck := gmailutil.NormalizeCompanyKey(a.Company); ck != "" && ck != "unknown" {
			byCompanyKey[ck] = append(byCompanyKey[ck], a.ID)
		}
	}
	for tk, appID := range threadMap {
		if app, exists := byID[appID]; exists {
			if _, already := byThreadKey[tk]; !already {
				byThreadKey[tk] = app
			}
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

		// 1. Exact canonical thread-ID match (primary gmail_link or secondary thread in application_threads).
		if ex, ok := byThreadKey[tKey]; ok {
			primaryKey := gmailutil.CanonicalThreadKey(ex.GmailLink)
			if primaryKey == tKey && (parsed.MessageCount > ex.MessageCount || ex.GmailLink != canonLink) {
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
			_ = db.RecordApplicationThread(s.db, tKey, ex.ID, parsed.MessageCount)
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
				_ = db.RecordApplicationThread(s.db, tKey, ex.ID, parsed.MessageCount)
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
	llmUsed := false
	llmErrStr := ""
	if len(pending) > 0 {
		if llmCfg, ok := llm.ConfigFromEnv(); ok {
			llmCfg.CandidateName = identity.Name
			llmCfg.CandidateEmails = identity.Emails
			rec, err := llm.NewReconciler(llmCfg)
			if err != nil {
				llmErrStr = err.Error()
			} else {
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
					llmErrStr = err.Error()
					log.Printf("warning: LLM thread reconciliation failed (falling back to deterministic parser): %v", err)
				} else {
					llmUsed = true
					decisions = res
				}
			}
		}
	}

	added := 0
	mergedCount := 0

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

		// Fallback deterministic company-key match when LLM wasn't invoked or left matched_application_id=0
		// (e.g. matching "Northwind" confirmation thread to "Northwind GmbH" Draft/Rejected record).
		if matchedID == 0 {
			if ids := byCompanyKey[gmailutil.NormalizeCompanyKey(company)]; len(ids) == 1 {
				candExisting := byID[ids[0]]
				ra := strings.ToLower(gmailutil.CleanMergedRole(candExisting.Role, "", "Applied"))
				rb := strings.ToLower(gmailutil.CleanMergedRole(role, "", "Applied"))
				if ra == "" || rb == "" || ra == rb || strings.Contains(strings.ToLower(candExisting.CurrentStatus), "draft") {
					matchedID = candExisting.ID
				}
			}
		}

		if matchedID > 0 {
			if ex, exists := byID[matchedID]; exists {
				newStatus := gmailutil.MergeStatus(ex.CurrentStatus, status)
				newRole := gmailutil.CleanMergedRole(ex.Role, role, newStatus)
				firstDate := ex.FirstContactDate
				if p.parsed.FirstContactDate != "" && (firstDate == "" || p.parsed.FirstContactDate < firstDate) {
					firstDate = p.parsed.FirstContactDate
				}

				newDate := ex.LatestUpdateDate
				newSubj := ex.LatestSubject
				newLink := ex.GmailLink
				// Only advance subject/link when this thread is newer or advances lifecycle status.
				if p.parsed.LatestUpdateDate > newDate || (p.parsed.LatestUpdateDate == newDate && newStatus != ex.CurrentStatus) {
					if p.parsed.LatestUpdateDate != "" {
						newDate = p.parsed.LatestUpdateDate
					}
					if p.parsed.LatestSubject != "" {
						newSubj = p.parsed.LatestSubject
					}
					newLink = p.canonLink
				}

				newNotes := ex.Notes
				if strings.Contains(strings.ToLower(ex.CurrentStatus), "draft") && newStatus != ex.CurrentStatus {
					if notes != "" && notes != "Synced from Gmail" {
						newNotes = notes
					} else {
						newNotes = "Application confirmed"
					}
				} else if notes != "" && notes != "Synced from Gmail" && !strings.Contains(newNotes, notes) {
					if newNotes == "" || newNotes == "Awaiting response" {
						newNotes = notes
					} else {
						newNotes += "; " + notes
					}
				}

				newThreads := ex.ThreadCount + 1
				newMsgs := ex.MessageCount + p.parsed.MessageCount
				if ex.ThreadCount >= 2 && p.parsed.LatestUpdateDate <= ex.LatestUpdateDate && newStatus == ex.CurrentStatus {
					newThreads = ex.ThreadCount
					newMsgs = maxInt(ex.MessageCount, p.parsed.MessageCount)
				}

				_, err := s.db.Exec(`
					UPDATE applications SET
						role = ?, current_status = ?, first_contact_date = ?, latest_update_date = ?,
						thread_count = ?, message_count = ?,
						latest_subject = ?, notes = ?, gmail_link = ?, updated_at = datetime('now')
					WHERE id = ?`,
					newRole, newStatus, firstDate, newDate,
					newThreads, newMsgs,
					newSubj, newNotes, newLink, ex.ID,
				)
				if err == nil {
					_ = db.RecordApplicationThread(s.db, p.threadKey, ex.ID, p.parsed.MessageCount)
					ex.Role = newRole
					ex.CurrentStatus = newStatus
					ex.FirstContactDate = firstDate
					ex.LatestUpdateDate = newDate
					ex.ThreadCount = newThreads
					ex.MessageCount = newMsgs
					ex.LatestSubject = newSubj
					ex.Notes = newNotes
					ex.GmailLink = newLink
					byID[ex.ID] = ex
					byThreadKey[p.threadKey] = ex
					mergedCount++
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
			_ = db.RecordApplicationThread(s.db, p.threadKey, newID, p.parsed.MessageCount)
			newApp := db.Application{
				ID:               newID,
				Company:          company,
				Role:             role,
				CurrentStatus:    status,
				FirstContactDate: p.parsed.FirstContactDate,
				LatestUpdateDate: p.parsed.LatestUpdateDate,
				ThreadCount:      1,
				MessageCount:     p.parsed.MessageCount,
				LatestSubject:    p.parsed.LatestSubject,
				Notes:            notes,
				GmailLink:        p.canonLink,
			}
			byID[newID] = newApp
			byThreadKey[p.threadKey] = newApp
			if ck := gmailutil.NormalizeCompanyKey(company); ck != "" && ck != "unknown" {
				byCompanyKey[ck] = append(byCompanyKey[ck], newID)
			}
			existingApps = append(existingApps, newApp)
		}
	}

	if newTok, err := ts.Token(); err == nil {
		if raw, err := json.Marshal(newTok); err == nil {
			_ = db.SaveOAuthToken(s.db, "google", string(raw))
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"checked":   len(listResp.Threads),
		"added":     added,
		"updated":   updated,
		"merged":    mergedCount + cleaned,
		"llm_used":  llmUsed,
		"llm_error": llmErrStr,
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
