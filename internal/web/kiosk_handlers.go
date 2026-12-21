package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Hardonian/FamilyBoard/internal/db"
	"github.com/Hardonian/FamilyBoard/internal/models"
	"github.com/Hardonian/FamilyBoard/internal/recurrence"
)

func (s *Server) handleKiosk(w http.ResponseWriter, r *http.Request) {
	// Issue physical localhost capability cookie if request is on loopback
	s.issueKioskCapabilityCookie(w, r)

	// Issue mobile capability cookie if a valid physical pairing token was scanned
	if pairToken := r.URL.Query().Get("pair"); pairToken != "" {
		if paired, err := s.redeemPairingToken(w, r, pairToken); err == nil && paired {
			_ = s.store.RecordAudit(r.Context(), &models.AuditEntry{
				ID: models.NewID("aud"), Actor: "pairing", Action: "device_pair",
				ResourceType: "paired_device", Details: "Paired a household device using a one-time code", IPAddress: remoteIP(r),
			})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/?pairing=invalid", http.StatusSeeOther)
		return
	}

	// Check if appliance needs first-run wizard setup
	meta, err := s.store.GetDeviceMetadata(r.Context())
	if err != nil || meta == nil {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	theme := s.cfg.Kiosk.Theme
	if theme == "auto" {
		nowStr := time.Now().Format("15:04")
		if nowStr >= s.cfg.Kiosk.NightStartsAt || nowStr < s.cfg.Kiosk.DayStartsAt {
			theme = "dark"
		} else {
			theme = "light"
		}
	}

	deviceName := s.cfg.Server.DeviceName
	if meta.DeviceName != "" {
		deviceName = meta.DeviceName
	}

	calendars, _ := s.store.ListDisplayCalendars(r.Context())
	if len(calendars) == 0 {
		_ = s.store.EnsureDefaultHouseholdCalendar(r.Context())
		calendars, _ = s.store.ListDisplayCalendars(r.Context())
	}
	people, _ := s.store.ListPeople(r.Context())
	templates, _ := s.store.ListQuickTemplates(r.Context())

	defaultView, _ := s.store.GetSetting(r.Context(), "kiosk_default_view")
	if defaultView == "" {
		defaultView = s.cfg.Kiosk.DefaultView
	}
	if defaultView == "" {
		defaultView = "hybrid"
	}

	timeFormat, _ := s.store.GetSetting(r.Context(), "kiosk_time_format")
	if timeFormat == "" {
		timeFormat = "12h"
	}

	birthdayHighlight, _ := s.store.GetSetting(r.Context(), "kiosk_birthday_highlight")
	if birthdayHighlight == "" {
		birthdayHighlight = "true"
	}
	hotspotPassword := ""
	if s.hasKioskCapability(r) {
		hotspotPassword = s.cfg.Security.HotspotPassword
	}

	data := map[string]interface{}{
		"Title":             deviceName,
		"Theme":             theme,
		"DeviceName":        deviceName,
		"Calendars":         calendars,
		"People":            people,
		"QuickTemplates":    templates,
		"DefaultView":       defaultView,
		"TimeFormat":        timeFormat,
		"BirthdayHighlight": birthdayHighlight == "true",
		"IsLocalhost":       s.isLocalhost(r),
		"HotspotPassword":   hotspotPassword,
	}

	s.render(w, "kiosk.html", data)
}

func (s *Server) handleAPICalendars(w http.ResponseWriter, r *http.Request) {
	calendars, err := s.store.ListDisplayCalendars(r.Context())
	if err != nil {
		slog.Error("Failed to list kiosk calendars", "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load calendars")
		return
	}

	if len(calendars) == 0 {
		_ = s.store.EnsureDefaultHouseholdCalendar(r.Context())
		calendars, _ = s.store.ListDisplayCalendars(r.Context())
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(calendars)
}

// KioskEventView provides a stripped, lightweight event representation for the kiosk UI,
// eliminating internal sync metadata (ETags, provider UIDs, versions, internal timestamps).
type KioskEventView struct {
	ID             string    `json:"id"`
	CalendarID     string    `json:"calendar_id"`
	Title          string    `json:"title"`
	StartAt        time.Time `json:"start_at"`
	EndAt          time.Time `json:"end_at"`
	AllDay         bool      `json:"all_day"`
	Location       string    `json:"location,omitempty"`
	Description    string    `json:"description,omitempty"`
	RecurrenceRule string    `json:"recurrence_rule,omitempty"`
	Status         string    `json:"status"`
}

func kioskEventView(ev *models.Event) KioskEventView {
	return KioskEventView{
		ID: ev.ID, CalendarID: ev.CalendarID, Title: ev.Title,
		StartAt: ev.StartAt, EndAt: ev.EndAt, AllDay: ev.AllDay,
		Location: ev.Location, Description: ev.Description,
		RecurrenceRule: ev.RecurrenceRule, Status: ev.Status,
	}
}

// handleAPIGetEventChanges returns a bounded set of current event records and
// tombstones for incremental SSE reconciliation. It intentionally exposes the
// same kiosk-safe shape as the window endpoint and excludes hidden calendars.
func (s *Server) handleAPIGetEventChanges(w http.ResponseWriter, r *http.Request) {
	rawIDs := strings.Split(r.URL.Query().Get("ids"), ",")
	if len(rawIDs) == 0 || (len(rawIDs) == 1 && strings.TrimSpace(rawIDs[0]) == "") {
		writeHardwareError(w, http.StatusBadRequest, "ids is required")
		return
	}
	if len(rawIDs) > maxSSEEventIDs {
		writeHardwareError(w, http.StatusBadRequest, "no more than 100 event ids may be requested")
		return
	}

	calendars, err := s.store.ListDisplayCalendars(r.Context())
	if err != nil {
		writeHardwareError(w, http.StatusInternalServerError, "failed to load visible calendars")
		return
	}
	visibleCalendars := make(map[string]struct{}, len(calendars))
	for i := range calendars {
		visibleCalendars[calendars[i].ID] = struct{}{}
	}

	seen := make(map[string]struct{}, len(rawIDs))
	events := make([]KioskEventView, 0, len(rawIDs))
	deletedIDs := make([]string, 0)
	for _, rawID := range rawIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || len(id) > 200 {
			writeHardwareError(w, http.StatusBadRequest, "event ids must be non-empty and at most 200 characters")
			return
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		event, err := s.store.GetEvent(r.Context(), id)
		if err != nil {
			writeHardwareError(w, http.StatusInternalServerError, "failed to load event changes")
			return
		}
		_, visible := visibleCalendars[eventCalendarID(event)]
		if event == nil || event.DeletedAt != nil || !visible {
			deletedIDs = append(deletedIDs, id)
			continue
		}
		events = append(events, kioskEventView(event))
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"events": events, "deleted_ids": deletedIDs,
	})
}

func eventCalendarID(event *models.Event) string {
	if event == nil {
		return ""
	}
	return event.CalendarID
}

func (s *Server) handleAPIGetEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	startStr := q.Get("start")
	endStr := q.Get("end")

	startAt := time.Now().AddDate(0, -1, 0)
	if startStr != "" {
		var err error
		startAt, err = time.Parse(time.RFC3339, startStr)
		if err != nil {
			writeHardwareError(w, http.StatusBadRequest, "start must use RFC3339 format")
			return
		}
	}
	endAt := time.Now().AddDate(0, 2, 0)
	if endStr != "" {
		var err error
		endAt, err = time.Parse(time.RFC3339, endStr)
		if err != nil {
			writeHardwareError(w, http.StatusBadRequest, "end must use RFC3339 format")
			return
		}
	}
	if !endAt.After(startAt) || endAt.Sub(startAt) > 366*24*time.Hour {
		writeHardwareError(w, http.StatusBadRequest, "event range must be positive and no longer than 366 days")
		return
	}

	events, err := s.store.ListEventsRange(r.Context(), startAt, endAt)
	if err != nil {
		slog.Error("Failed to list kiosk events", "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load events")
		return
	}

	masters, err := s.store.ListRecurringMasters(r.Context(), endAt)
	if err != nil {
		slog.Warn("Failed to list recurring event masters; falling back to range events", "err", err)
	}

	var exceptions map[string][]time.Time
	if len(masters) > 0 {
		masterIDs := make([]string, 0, len(masters)*2)
		for _, m := range masters {
			masterIDs = append(masterIDs, m.ID)
			if m.ProviderUID != "" {
				masterIDs = append(masterIDs, m.ProviderUID)
			}
		}
		var excErr error
		exceptions, excErr = s.store.ListRecurrenceExceptions(r.Context(), masterIDs)
		if excErr != nil {
			slog.Warn("Failed to list recurrence exceptions", "err", excErr)
		}
	}

	// Filter base events: single events and detached exceptions (RecurrenceRule == "")
	var views []KioskEventView
	for _, ev := range events {
		if ev.RecurrenceRule == "" {
			views = append(views, kioskEventView(&ev))
		}
	}

	// Expand recurring masters into occurrence instances within the window
	for _, m := range masters {
		rule, err := recurrence.Parse(m.RecurrenceRule)
		if err != nil {
			// If rule is unsupported/malformed, include master if its original start falls in window
			if !m.StartAt.Before(startAt) && m.StartAt.Before(endAt) {
				views = append(views, KioskEventView{
					ID:             m.ID,
					CalendarID:     m.CalendarID,
					Title:          m.Title,
					StartAt:        m.StartAt,
					EndAt:          m.EndAt,
					AllDay:         m.AllDay,
					Location:       m.Location,
					Description:    m.Description,
					RecurrenceRule: m.RecurrenceRule,
					Status:         m.Status,
				})
			}
			continue
		}

		loc := time.UTC
		if m.Timezone != "" {
			if l, err := time.LoadLocation(m.Timezone); err == nil {
				loc = l
			}
		}

		var exList []time.Time
		if exceptions != nil {
			if ex, ok := exceptions[m.ID]; ok {
				exList = append(exList, ex...)
			}
			if m.ProviderUID != "" {
				if ex, ok := exceptions[m.ProviderUID]; ok {
					exList = append(exList, ex...)
				}
			}
		}

		occurrences := recurrence.Expand(rule, m.StartAt, loc, startAt, endAt, exList)
		dur := m.EndAt.Sub(m.StartAt)
		if dur <= 0 {
			if m.AllDay {
				dur = 24 * time.Hour
			} else {
				dur = time.Hour
			}
		}

		for _, occ := range occurrences {
			occID := fmt.Sprintf("%s_%s", m.ID, occ.Format("20060102T150405"))
			views = append(views, KioskEventView{
				ID:             occID,
				CalendarID:     m.CalendarID,
				Title:          m.Title,
				StartAt:        occ,
				EndAt:          occ.Add(dur),
				AllDay:         m.AllDay,
				Location:       m.Location,
				Description:    m.Description,
				RecurrenceRule: m.RecurrenceRule,
				Status:         m.Status,
			})
		}
	}

	sort.Slice(views, func(i, j int) bool {
		if views[i].StartAt.Equal(views[j].StartAt) {
			return views[i].ID < views[j].ID
		}
		return views[i].StartAt.Before(views[j].StartAt)
	})

	if len(views) > db.MaxEventsPerWindow {
		views = views[:db.MaxEventsPerWindow]
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(views)
}

func (s *Server) handleAPICreateEvent(w http.ResponseWriter, r *http.Request) {
	var ev models.Event
	if !decodeRequestJSON(w, r, &ev) {
		return
	}

	if err := validateEventInput(&ev); err != nil {
		writeHardwareError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Enforce writable calendar privilege boundary
	cal, err := s.isCalendarWritable(r.Context(), ev.CalendarID)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	now := time.Now()
	if ev.ID == "" {
		ev.ID = models.NewID("evt-local")
	}
	ev.Provider = cal.Provider
	ev.Source = "kiosk"
	ev.Status = "confirmed"
	ev.LocalCreatedAt = now
	ev.LocalUpdatedAt = now

	// 1. Transactionally persist to local SQLite database and enqueue outbound mutation if cloud-synced
	var mutation *models.MutationQueueItem
	if cal.Provider != "local" && cal.OAuthAccountID != "" {
		payload, _ := json.Marshal(ev)
		mutation = &models.MutationQueueItem{
			ID:             models.NewID("mut"),
			Operation:      "create",
			Provider:       cal.Provider,
			CalendarID:     cal.ID,
			LocalEventID:   ev.ID,
			Payload:        string(payload),
			IdempotencyKey: fmt.Sprintf("idemp-%s", ev.ID),
			AttemptCount:   0,
			NextAttemptAt:  now,
			State:          models.QueuePending,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
	}

	if err := s.store.UpsertEventAndEnqueueMutation(r.Context(), &ev, mutation); err != nil {
		slog.Error("Failed to save kiosk event", "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to save event locally")
		return
	}
	s.recordAudit(r, "event_create", "event", ev.ID, "Created from kiosk on calendar "+ev.CalendarID)

	// 3. Trigger background queue processing (if mutation enqueued) & SSE broadcast
	go func() {
		if mutation != nil && s.queueEngine != nil {
			_ = s.queueEngine.ProcessBatch(context.Background(), 5)
		}
		s.BroadcastEventChange("create", ev.ID, ev.CalendarID)
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(ev)
}

func (s *Server) handleAPIUpdateEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	existing, err := s.store.GetEvent(r.Context(), id)
	if err != nil || existing == nil {
		http.Error(w, "event not found", http.StatusNotFound)
		return
	}

	var request struct {
		CalendarID     *string    `json:"calendar_id"`
		Title          *string    `json:"title"`
		Description    *string    `json:"description"`
		Location       *string    `json:"location"`
		StartAt        *time.Time `json:"start_at"`
		EndAt          *time.Time `json:"end_at"`
		AllDay         *bool      `json:"all_day"`
		RecurrenceRule *string    `json:"recurrence_rule"`
	}
	if !decodeRequestJSON(w, r, &request) {
		return
	}
	update := *existing
	if request.CalendarID != nil {
		update.CalendarID = *request.CalendarID
	}
	if request.Title != nil {
		update.Title = *request.Title
	}
	if request.Description != nil {
		update.Description = *request.Description
	}
	if request.Location != nil {
		update.Location = *request.Location
	}
	if request.StartAt != nil {
		update.StartAt = *request.StartAt
	}
	if request.EndAt != nil {
		update.EndAt = *request.EndAt
	}
	if request.AllDay != nil {
		update.AllDay = *request.AllDay
	}
	if request.RecurrenceRule != nil {
		update.RecurrenceRule = *request.RecurrenceRule
	}
	if err := validateEventInput(&update); err != nil {
		writeHardwareError(w, http.StatusBadRequest, err.Error())
		return
	}

	if update.CalendarID != existing.CalendarID {
		cal, err := s.isCalendarWritable(r.Context(), update.CalendarID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		existing.CalendarID = cal.ID
		existing.Provider = cal.Provider
	}

	existing.Title = update.Title
	existing.Description = update.Description
	existing.Location = update.Location
	existing.StartAt = update.StartAt
	existing.EndAt = update.EndAt
	existing.AllDay = update.AllDay
	existing.RecurrenceRule = update.RecurrenceRule
	existing.Source = "kiosk"
	existing.LocalUpdatedAt = time.Now()

	var mutation *models.MutationQueueItem
	if existing.Provider != "local" {
		payload, _ := json.Marshal(existing)
		mutation = &models.MutationQueueItem{
			ID:             models.NewID("mut"),
			Operation:      "update",
			Provider:       existing.Provider,
			CalendarID:     existing.CalendarID,
			LocalEventID:   existing.ID,
			Payload:        string(payload),
			IdempotencyKey: fmt.Sprintf("idemp-upd-%s-%d", existing.ID, existing.LocalUpdatedAt.UnixNano()),
			AttemptCount:   0,
			NextAttemptAt:  time.Now(),
			State:          models.QueuePending,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		}
	}

	if err := s.store.UpsertEventAndEnqueueMutation(r.Context(), existing, mutation); err != nil {
		slog.Error("Failed to update kiosk event", "event_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to update event locally")
		return
	}
	s.recordAudit(r, "event_update", "event", existing.ID, "Updated from kiosk")

	go func() {
		if mutation != nil && s.queueEngine != nil {
			_ = s.queueEngine.ProcessBatch(context.Background(), 5)
		}
		s.BroadcastEventChange("update", existing.ID, existing.CalendarID)
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(existing)
}

func (s *Server) handleAPIDeleteEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	existing, err := s.store.GetEvent(r.Context(), id)
	if err != nil || existing == nil {
		http.Error(w, "event not found", http.StatusNotFound)
		return
	}

	var mutation *models.MutationQueueItem
	if existing.Provider != "local" {
		payload, _ := json.Marshal(existing)
		mutation = &models.MutationQueueItem{
			ID:             models.NewID("mut"),
			Operation:      "delete",
			Provider:       existing.Provider,
			CalendarID:     existing.CalendarID,
			LocalEventID:   existing.ID,
			Payload:        string(payload),
			IdempotencyKey: fmt.Sprintf("idemp-del-%s-%d", existing.ID, time.Now().UnixNano()),
			AttemptCount:   0,
			NextAttemptAt:  time.Now(),
			State:          models.QueuePending,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		}
	}

	if err := s.store.SoftDeleteEventAndEnqueueMutation(r.Context(), id, mutation); err != nil {
		slog.Error("Failed to delete kiosk event", "event_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to delete event locally")
		return
	}
	s.recordAudit(r, "event_delete", "event", id, "Soft-deleted from kiosk; restore remains available")

	go func() {
		if mutation != nil && s.queueEngine != nil {
			_ = s.queueEngine.ProcessBatch(context.Background(), 5)
		}
		s.BroadcastEventChange("delete", existing.ID, existing.CalendarID)
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "deleted", "id": id, "event": existing})
}

func (s *Server) handleAPIRestoreEvent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}

	restored, err := s.store.GetEvent(r.Context(), id)
	if err != nil || restored == nil {
		http.Error(w, "event not found", http.StatusNotFound)
		return
	}

	var mutation *models.MutationQueueItem
	if restored.Provider != "local" {
		payload, _ := json.Marshal(restored)
		mutation = &models.MutationQueueItem{
			ID:             models.NewID("mut"),
			Operation:      "create",
			Provider:       restored.Provider,
			CalendarID:     restored.CalendarID,
			LocalEventID:   restored.ID,
			Payload:        string(payload),
			IdempotencyKey: fmt.Sprintf("idemp-rest-%s-%d", restored.ID, time.Now().UnixNano()),
			AttemptCount:   0,
			NextAttemptAt:  time.Now(),
			State:          models.QueuePending,
			CreatedAt:      time.Now(),
			UpdatedAt:      time.Now(),
		}
	}

	if err := s.store.RestoreEventAndEnqueueMutation(r.Context(), id, mutation); err != nil {
		slog.Error("Failed to restore kiosk event", "event_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to restore event locally")
		return
	}
	s.recordAudit(r, "event_restore", "event", id, "Restored from kiosk")

	go func() {
		if mutation != nil && s.queueEngine != nil {
			_ = s.queueEngine.ProcessBatch(context.Background(), 5)
		}
		s.BroadcastEventChange("restore", restored.ID, restored.CalendarID)
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "restored", "id": id, "event": restored})
}

func (s *Server) handleAPIGetTemplates(w http.ResponseWriter, r *http.Request) {
	templates, err := s.store.ListQuickTemplates(r.Context())
	if err != nil {
		slog.Error("Failed to list quick templates", "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load quick templates")
		return
	}
	if templates == nil {
		templates = []models.QuickTemplate{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(templates)
}

type parseNaturalRequest struct {
	Text string `json:"text"`
}

type parseNaturalResponse struct {
	Title            string    `json:"title"`
	StartAt          time.Time `json:"start_at"`
	EndAt            time.Time `json:"end_at"`
	AllDay           bool      `json:"all_day"`
	Location         string    `json:"location"`
	Confidence       float64   `json:"confidence"`
	AmbiguityReasons []string  `json:"ambiguity_reasons,omitempty"`
}

func (s *Server) handleAPIParseNatural(w http.ResponseWriter, r *http.Request) {
	var req parseNaturalRequest
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	if req.Text == "" || len(req.Text) > 1000 {
		writeHardwareError(w, http.StatusBadRequest, "text must be between 1 and 1000 characters")
		return
	}

	parsed, err := s.nlParser.Parse(req.Text, "", time.Now())
	if err != nil {
		http.Error(w, "parse error: "+err.Error(), http.StatusBadRequest)
		return
	}

	resp := parseNaturalResponse{
		Title:            parsed.Title,
		StartAt:          parsed.StartAt,
		EndAt:            parsed.EndAt,
		AllDay:           parsed.AllDay,
		Location:         parsed.Location,
		Confidence:       parsed.Confidence,
		AmbiguityReasons: parsed.AmbiguityReasons,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleAPIGetCandidates(w http.ResponseWriter, r *http.Request) {
	candidates, err := s.store.ListCandidates(r.Context(), models.CandidatePending, 50, 0)
	if err != nil {
		slog.Error("Failed to list pending kiosk candidates", "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load pending candidates")
		return
	}
	if candidates == nil {
		candidates = []models.EventCandidate{}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_ = json.NewEncoder(w).Encode(candidates)
}

func (s *Server) handleAPIApproveCandidate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeHardwareError(w, http.StatusBadRequest, "missing candidate id")
		return
	}

	cand, err := s.store.GetCandidate(r.Context(), id)
	if err != nil {
		slog.Error("Failed to load candidate for approval", "candidate_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load candidate")
		return
	}
	if cand == nil {
		writeHardwareError(w, http.StatusNotFound, "candidate not found")
		return
	}
	if cand.State != models.CandidatePending {
		writeHardwareError(w, http.StatusConflict, "candidate has already been reviewed")
		return
	}

	var req struct {
		As         string `json:"as"`
		CalendarID string `json:"calendar_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if !decodeRequestJSON(w, r, &req) {
			return
		}
	}

	kind := strings.ToLower(strings.TrimSpace(req.As))
	if kind == "" {
		kind = "event"
	}
	if kind != "event" && kind != "task" {
		writeHardwareError(w, http.StatusBadRequest, "as must be 'event' or 'task'")
		return
	}

	calendarID := strings.TrimSpace(req.CalendarID)
	if calendarID == "" {
		calendarID = strings.TrimSpace(cand.SuggestedCalendarID)
	}
	if calendarID == "" {
		if defaultCal, _ := s.store.GetDefaultWriteCalendar(r.Context()); defaultCal != nil {
			calendarID = defaultCal.ID
		}
	}
	if calendarID == "" {
		writeHardwareError(w, http.StatusBadRequest, "no writable calendar configured")
		return
	}

	cal, err := s.isCalendarWritable(r.Context(), calendarID)
	if err != nil {
		writeHardwareError(w, http.StatusBadRequest, err.Error())
		return
	}

	title := strings.TrimSpace(cand.Title)
	if kind == "task" && !strings.HasPrefix(strings.ToLower(title), "chore:") {
		title = "Chore: " + title
	}
	startAt := cand.StartAt
	endAt := cand.EndAt
	if !endAt.After(startAt) {
		if cand.AllDay {
			endAt = startAt.Add(24 * time.Hour)
		} else {
			endAt = startAt.Add(time.Hour)
		}
	}

	now := time.Now()
	ev := models.Event{
		ID:             models.NewID("evt-cand"),
		Provider:       cal.Provider,
		CalendarID:     cal.ID,
		Title:          title,
		Description:    cand.Description,
		Location:       cand.Location,
		StartAt:        startAt,
		EndAt:          endAt,
		Timezone:       cand.Timezone,
		AllDay:         cand.AllDay,
		Status:         "confirmed",
		Source:         "email_candidate",
		LocalCreatedAt: now,
		LocalUpdatedAt: now,
	}
	if err := validateEventInput(&ev); err != nil {
		writeHardwareError(w, http.StatusBadRequest, err.Error())
		return
	}

	var mutation *models.MutationQueueItem
	if cal.Provider != "local" && cal.OAuthAccountID != "" {
		payload, _ := json.Marshal(ev)
		mutation = &models.MutationQueueItem{
			ID:             models.NewID("mut"),
			Operation:      "create",
			Provider:       cal.Provider,
			CalendarID:     cal.ID,
			LocalEventID:   ev.ID,
			Payload:        string(payload),
			IdempotencyKey: fmt.Sprintf("idemp-cand-%s", cand.ID),
			AttemptCount:   0,
			NextAttemptAt:  now,
			State:          models.QueuePending,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
	}

	if err := s.store.UpsertEventAndEnqueueMutation(r.Context(), &ev, mutation); err != nil {
		slog.Error("Failed to approve kiosk candidate", "candidate_id", cand.ID, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to create event from candidate")
		return
	}
	if err := s.store.UpdateCandidateState(r.Context(), cand.ID, models.CandidateApproved, "kiosk"); err != nil {
		slog.Error("Failed to mark candidate approved", "candidate_id", cand.ID, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to update candidate state")
		return
	}
	s.recordAudit(r, "candidate_approve", "event_candidate", cand.ID, "Approved from kiosk as "+kind+" on calendar "+cal.ID)

	go func() {
		if mutation != nil && s.queueEngine != nil {
			_ = s.queueEngine.ProcessBatch(context.Background(), 5)
		}
		s.BroadcastEventChange("create", ev.ID, ev.CalendarID)
	}()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":       "approved",
		"candidate_id": cand.ID,
		"as":           kind,
		"event":        ev,
	})
}

func (s *Server) handleAPIDismissCandidate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeHardwareError(w, http.StatusBadRequest, "missing candidate id")
		return
	}

	cand, err := s.store.GetCandidate(r.Context(), id)
	if err != nil {
		slog.Error("Failed to load candidate for dismissal", "candidate_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load candidate")
		return
	}
	if cand == nil {
		writeHardwareError(w, http.StatusNotFound, "candidate not found")
		return
	}

	if err := s.store.UpdateCandidateState(r.Context(), cand.ID, models.CandidateRejected, "kiosk"); err != nil {
		slog.Error("Failed to dismiss kiosk candidate", "candidate_id", cand.ID, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to dismiss candidate")
		return
	}
	s.recordAudit(r, "candidate_dismiss", "event_candidate", cand.ID, "Dismissed from kiosk")

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":       "dismissed",
		"candidate_id": cand.ID,
	})
}

func (s *Server) handleAPIRestoreCandidate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeHardwareError(w, http.StatusBadRequest, "missing candidate id")
		return
	}

	cand, err := s.store.GetCandidate(r.Context(), id)
	if err != nil {
		slog.Error("Failed to load candidate for restore", "candidate_id", id, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to load candidate")
		return
	}
	if cand == nil {
		writeHardwareError(w, http.StatusNotFound, "candidate not found")
		return
	}

	if err := s.store.UpdateCandidateState(r.Context(), cand.ID, models.CandidatePending, "kiosk"); err != nil {
		slog.Error("Failed to restore kiosk candidate", "candidate_id", cand.ID, "err", err)
		writeHardwareError(w, http.StatusInternalServerError, "failed to restore candidate")
		return
	}
	s.recordAudit(r, "candidate_restore", "event_candidate", cand.ID, "Restored from kiosk undo toast")

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":       "pending",
		"candidate_id": cand.ID,
	})
}

func validateEventInput(event *models.Event) error {
	event.Title = strings.TrimSpace(event.Title)
	event.CalendarID = strings.TrimSpace(event.CalendarID)
	event.Location = strings.TrimSpace(event.Location)
	event.Description = strings.TrimSpace(event.Description)
	if event.Title == "" || event.CalendarID == "" {
		return fmt.Errorf("event title and destination calendar are required")
	}
	if len(event.Title) > 200 {
		return fmt.Errorf("event title must be at most 200 characters")
	}
	if len(event.Location) > 500 || len(event.Description) > 10000 || len(event.RecurrenceRule) > 2000 {
		return fmt.Errorf("event details exceed the supported length")
	}
	if event.StartAt.IsZero() || event.EndAt.IsZero() || !event.EndAt.After(event.StartAt) {
		return fmt.Errorf("event end time must be after its start time")
	}
	return nil
}

func (s *Server) handleSSEStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	// The HTTP server has a finite write timeout for ordinary responses. Clear
	// it for this intentionally long-lived stream.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	clientCh := make(chan string, 10)

	s.sseMu.Lock()
	s.sseClients[clientCh] = struct{}{}
	s.sseMu.Unlock()

	defer func() {
		s.sseMu.Lock()
		delete(s.sseClients, clientCh)
		s.sseMu.Unlock()
		close(clientCh)
	}()

	// Send retry interval (2.5 seconds) and initial connected event
	fmt.Fprintf(w, "retry: 2500\n\n")
	fmt.Fprintf(w, "data: connected\n\n")
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-clientCh:
			if !ok {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", msg); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
