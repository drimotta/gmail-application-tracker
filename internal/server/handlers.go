// Package server implements the HTTP Basic Auth middleware, JSON REST API,
// Gmail OAuth2 sync endpoints, and embedded single-page frontend.
package server

import (
	"database/sql"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"application-tracker/internal/db"
	"application-tracker/internal/gmailutil"
)

//go:embed static/*
var staticFS embed.FS

// Server holds the database connection and HTTP router for the application tracker.
type Server struct {
	db  *sql.DB
	mux *http.ServeMux
}

// New creates a configured Server with all API and static routes registered.
func New(conn *sql.DB) *Server {
	s := &Server{
		db:  conn,
		mux: http.NewServeMux(),
	}
	s.routes()
	return s
}

// Handler returns the root http.Handler for the server.
func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("GET /api/applications", s.handleListApplications)
	s.mux.HandleFunc("POST /api/applications", s.handleCreateApplication)
	s.mux.HandleFunc("POST /api/applications/merge", s.handleMergeApplications)
	s.mux.HandleFunc("PUT /api/applications/{id}", s.handleUpdateApplication)
	s.mux.HandleFunc("DELETE /api/applications/{id}", s.handleDeleteApplication)
	s.mux.HandleFunc("GET /api/stats", s.handleStats)
	s.mux.HandleFunc("GET /api/history", s.handleListHistory)
	s.mux.HandleFunc("GET /api/history/periods", s.handleHistoryPeriods)
	s.mux.HandleFunc("GET /auth/google", s.handleGoogleAuth)
	s.mux.HandleFunc("GET /auth/google/callback", s.handleGoogleCallback)
	s.mux.HandleFunc("GET /api/gmail/status", s.handleGmailStatus)
	s.mux.HandleFunc("POST /api/gmail/sync", s.handleGmailSync)

	sub, err := fs.Sub(staticFS, "static")
	if err == nil {
		s.mux.Handle("GET /", http.FileServer(http.FS(sub)))
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleListApplications returns active job hunt applications filtered by optional
// query parameters: q (company/role/notes/subject/channel), status, and language.
func (s *Server) handleListApplications(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	lang := strings.TrimSpace(r.URL.Query().Get("language"))

	var clauses []string
	var args []any

	if q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, `(company LIKE ? OR role LIKE ? OR notes LIKE ? OR latest_subject LIKE ? OR channel_or_ats LIKE ?)`)
		args = append(args, like, like, like, like, like)
	}
	if status != "" {
		clauses = append(clauses, `current_status = ?`)
		args = append(args, status)
	}
	if lang != "" {
		clauses = append(clauses, `language = ?`)
		args = append(args, lang)
	}

	query := `SELECT id, company, role, current_status, first_contact_date, latest_update_date,
		days_since_update, channel_or_ats, email_used, language, is_labeled,
		thread_count, message_count, contact_or_sender, latest_subject, notes, gmail_link,
		created_at, updated_at FROM applications`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY latest_update_date DESC, id DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	apps := make([]db.Application, 0)
	for rows.Next() {
		var a db.Application
		if err := rows.Scan(
			&a.ID, &a.Company, &a.Role, &a.CurrentStatus, &a.FirstContactDate,
			&a.LatestUpdateDate, &a.DaysSinceUpdate, &a.ChannelOrATS, &a.EmailUsed,
			&a.Language, &a.IsLabeled, &a.ThreadCount, &a.MessageCount,
			&a.ContactOrSender, &a.LatestSubject, &a.Notes, &a.GmailLink,
			&a.CreatedAt, &a.UpdatedAt,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		apps = append(apps, a)
	}
	writeJSON(w, http.StatusOK, apps)
}

// handleCreateApplication inserts a new job application into SQLite.
func (s *Server) handleCreateApplication(w http.ResponseWriter, r *http.Request) {
	var in db.Application
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	in.Company = strings.TrimSpace(in.Company)
	if in.Company == "" {
		writeError(w, http.StatusBadRequest, "company is required")
		return
	}
	if in.CurrentStatus == "" {
		in.CurrentStatus = "Applied"
	}
	today := time.Now().Format("2006-01-02")
	if in.FirstContactDate == "" {
		in.FirstContactDate = today
	}
	if in.LatestUpdateDate == "" {
		in.LatestUpdateDate = today
	}
	if in.Language == "" {
		in.Language = "EN"
	}
	if in.ThreadCount == 0 {
		in.ThreadCount = 1
	}
	if in.MessageCount == 0 {
		in.MessageCount = 1
	}

	res, err := s.db.Exec(`
		INSERT INTO applications (
			company, role, current_status, first_contact_date, latest_update_date,
			days_since_update, channel_or_ats, email_used, language, is_labeled,
			thread_count, message_count, contact_or_sender, latest_subject, notes, gmail_link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Company, in.Role, in.CurrentStatus, in.FirstContactDate, in.LatestUpdateDate,
		in.DaysSinceUpdate, in.ChannelOrATS, in.EmailUsed, in.Language, in.IsLabeled,
		in.ThreadCount, in.MessageCount, in.ContactOrSender, in.LatestSubject, in.Notes, in.GmailLink,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	id, _ := res.LastInsertId()
	in.ID = id
	writeJSON(w, http.StatusCreated, in)
}

// handleUpdateApplication updates an existing application by ID.
func (s *Server) handleUpdateApplication(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid application id")
		return
	}

	var in db.Application
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(in.Company) == "" {
		writeError(w, http.StatusBadRequest, "company is required")
		return
	}

	res, err := s.db.Exec(`
		UPDATE applications SET
			company = ?, role = ?, current_status = ?, first_contact_date = ?,
			latest_update_date = ?, days_since_update = ?, channel_or_ats = ?,
			email_used = ?, language = ?, thread_count = ?, message_count = ?,
			contact_or_sender = ?, latest_subject = ?, notes = ?, gmail_link = ?,
			updated_at = datetime('now')
		WHERE id = ?`,
		strings.TrimSpace(in.Company), in.Role, in.CurrentStatus, in.FirstContactDate,
		in.LatestUpdateDate, in.DaysSinceUpdate, in.ChannelOrATS,
		in.EmailUsed, in.Language, in.ThreadCount, in.MessageCount,
		in.ContactOrSender, in.LatestSubject, in.Notes, in.GmailLink, id,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		writeError(w, http.StatusNotFound, "application not found")
		return
	}
	in.ID = id
	writeJSON(w, http.StatusOK, in)
}

// handleDeleteApplication removes an application by ID.
func (s *Server) handleDeleteApplication(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid application id")
		return
	}
	res, err := s.db.Exec(`DELETE FROM applications WHERE id = ?`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		writeError(w, http.StatusNotFound, "application not found")
		return
	}
	_, _ = s.db.Exec(`DELETE FROM application_threads WHERE application_id = ?`, id)
	w.WriteHeader(http.StatusNoContent)
}

// handleMergeApplications combines multiple duplicate application rows into a single kept row.
func (s *Server) handleMergeApplications(w http.ResponseWriter, r *http.Request) {
	var req struct {
		KeepID   int64   `json:"keep_id"`
		MergeIDs []int64 `json:"merge_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.KeepID <= 0 || len(req.MergeIDs) == 0 {
		writeError(w, http.StatusBadRequest, "keep_id and non-empty merge_ids are required")
		return
	}

	tx, err := s.db.Begin()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()

	loadApp := func(id int64) (db.Application, error) {
		var a db.Application
		err := tx.QueryRow(`
			SELECT id, company, role, current_status, first_contact_date, latest_update_date,
				channel_or_ats, email_used, language, thread_count, message_count,
				contact_or_sender, latest_subject, notes, gmail_link
			FROM applications WHERE id = ?`, id).Scan(
			&a.ID, &a.Company, &a.Role, &a.CurrentStatus, &a.FirstContactDate, &a.LatestUpdateDate,
			&a.ChannelOrATS, &a.EmailUsed, &a.Language, &a.ThreadCount, &a.MessageCount,
			&a.ContactOrSender, &a.LatestSubject, &a.Notes, &a.GmailLink,
		)
		return a, err
	}

	keep, err := loadApp(req.KeepID)
	if err != nil {
		writeError(w, http.StatusNotFound, "keep_id not found")
		return
	}

	for _, mid := range req.MergeIDs {
		if mid == req.KeepID {
			continue
		}
		other, err := loadApp(mid)
		if err != nil {
			continue
		}
		keep.ThreadCount += other.ThreadCount
		keep.MessageCount += other.MessageCount
		keep.CurrentStatus = gmailutil.MergeStatus(keep.CurrentStatus, other.CurrentStatus)
		keep.Role = gmailutil.CleanMergedRole(keep.Role, other.Role, keep.CurrentStatus)
		if other.FirstContactDate != "" && (keep.FirstContactDate == "" || other.FirstContactDate < keep.FirstContactDate) {
			keep.FirstContactDate = other.FirstContactDate
		}
		if other.LatestUpdateDate != "" && (keep.LatestUpdateDate == "" || other.LatestUpdateDate > keep.LatestUpdateDate) {
			keep.LatestUpdateDate = other.LatestUpdateDate
		}
		if keep.ChannelOrATS == "" || keep.ChannelOrATS == "Gmail Sync" {
			if other.ChannelOrATS != "" {
				keep.ChannelOrATS = other.ChannelOrATS
			}
		}
		if keep.GmailLink == "" {
			keep.GmailLink = other.GmailLink
		}
		if otherKey := gmailutil.CanonicalThreadKey(other.GmailLink); strings.HasPrefix(otherKey, "thread-f:") {
			_, _ = tx.Exec(`
				INSERT INTO application_threads (thread_key, application_id, message_count, updated_at)
				VALUES (?, ?, ?, datetime('now'))
				ON CONFLICT(thread_key) DO UPDATE SET application_id = excluded.application_id, updated_at = datetime('now')
			`, otherKey, keep.ID, other.MessageCount)
		}
		if other.Notes != "" && other.Notes != keep.Notes && other.Notes != "Imported from Gmail" && other.Notes != "Synced from Gmail" {
			if keep.Notes != "" {
				keep.Notes += "\n" + other.Notes
			} else {
				keep.Notes = other.Notes
			}
		}
		if _, err := tx.Exec(`DELETE FROM applications WHERE id = ?`, mid); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	if _, err := tx.Exec(`
		UPDATE applications SET
			role = ?, current_status = ?, first_contact_date = ?, latest_update_date = ?,
			channel_or_ats = ?, thread_count = ?, message_count = ?,
			notes = ?, gmail_link = ?, updated_at = datetime('now')
		WHERE id = ?`,
		keep.Role, keep.CurrentStatus, keep.FirstContactDate, keep.LatestUpdateDate,
		keep.ChannelOrATS, keep.ThreadCount, keep.MessageCount,
		keep.Notes, keep.GmailLink, keep.ID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, keep)
}

type countItem struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// handleStats returns aggregate counts for the active job hunt dashboard.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	type statsResponse struct {
		TotalApplications int         `json:"total_applications"`
		TotalHistory      int         `json:"total_history"`
		ByStatus          []countItem `json:"by_status"`
		ByChannel         []countItem `json:"by_channel"`
		ByLanguage        []countItem `json:"by_language"`
	}

	var resp statsResponse
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM applications`).Scan(&resp.TotalApplications)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM history_events`).Scan(&resp.TotalHistory)

	resp.ByStatus = queryCounts(s.db, `SELECT current_status, COUNT(*) FROM applications GROUP BY current_status ORDER BY COUNT(*) DESC`)
	resp.ByChannel = queryCounts(s.db, `SELECT channel_or_ats, COUNT(*) FROM applications GROUP BY channel_or_ats ORDER BY COUNT(*) DESC LIMIT 10`)
	resp.ByLanguage = queryCounts(s.db, `SELECT language, COUNT(*) FROM applications GROUP BY language ORDER BY COUNT(*) DESC`)

	writeJSON(w, http.StatusOK, resp)
}

func queryCounts(conn *sql.DB, query string) []countItem {
	out := make([]countItem, 0)
	rows, err := conn.Query(query)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var item countItem
		if err := rows.Scan(&item.Label, &item.Count); err == nil {
			if item.Label == "" {
				item.Label = "Unknown"
			}
			out = append(out, item)
		}
	}
	return out
}

// handleListHistory returns historical job hunt events with optional filters.
func (s *Server) handleListHistory(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	category := strings.TrimSpace(r.URL.Query().Get("category"))

	var clauses []string
	var args []any

	if q != "" {
		like := "%" + q + "%"
		clauses = append(clauses, `(company_or_sender LIKE ? OR subject LIKE ? OR sender_email LIKE ?)`)
		args = append(args, like, like, like)
	}
	if period != "" {
		clauses = append(clauses, `period_number = ?`)
		args = append(args, period)
	}
	if category != "" {
		clauses = append(clauses, `email_category = ?`)
		args = append(args, category)
	}

	query := `SELECT id, period_number, active_job_hunt_period, career_transition, exit_context,
		date, year_month, direction, company_or_sender, sender_email, subject,
		email_category, message_count, gmail_label, gmail_link FROM history_events`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY date DESC, id DESC LIMIT 500"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	events := make([]db.HistoryEvent, 0)
	for rows.Next() {
		var e db.HistoryEvent
		if err := rows.Scan(
			&e.ID, &e.PeriodNumber, &e.ActiveJobHuntPeriod, &e.CareerTransition, &e.ExitContext,
			&e.Date, &e.YearMonth, &e.Direction, &e.CompanyOrSender, &e.SenderEmail,
			&e.Subject, &e.EmailCategory, &e.MessageCount, &e.GmailLabel, &e.GmailLink,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		events = append(events, e)
	}
	writeJSON(w, http.StatusOK, events)
}

// handleHistoryPeriods returns a summary of each historical job hunt period.
func (s *Server) handleHistoryPeriods(w http.ResponseWriter, r *http.Request) {
	type periodSummary struct {
		PeriodNumber        int    `json:"period_number"`
		ActiveJobHuntPeriod string `json:"active_job_hunt_period"`
		CareerTransition    string `json:"career_transition"`
		ExitContext         string `json:"exit_context"`
		EventCount          int    `json:"event_count"`
		FirstDate           string `json:"first_date"`
		LastDate            string `json:"last_date"`
	}

	rows, err := s.db.Query(`
		SELECT period_number, active_job_hunt_period, career_transition, exit_context,
			COUNT(*) as event_count, MIN(date) as first_date, MAX(date) as last_date
		FROM history_events
		GROUP BY period_number, active_job_hunt_period, career_transition, exit_context
		ORDER BY period_number ASC
	`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	periods := make([]periodSummary, 0)
	for rows.Next() {
		var p periodSummary
		if err := rows.Scan(
			&p.PeriodNumber, &p.ActiveJobHuntPeriod, &p.CareerTransition, &p.ExitContext,
			&p.EventCount, &p.FirstDate, &p.LastDate,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		periods = append(periods, p)
	}
	writeJSON(w, http.StatusOK, periods)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
