package candidates

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/Hardonian/FamilyBoard/internal/db"
	"github.com/Hardonian/FamilyBoard/internal/dedupe"
	"github.com/Hardonian/FamilyBoard/internal/mail"
	"github.com/Hardonian/FamilyBoard/internal/mail/ics"
	"github.com/Hardonian/FamilyBoard/internal/mail/mime"
	"github.com/Hardonian/FamilyBoard/internal/mail/parser"
	"github.com/Hardonian/FamilyBoard/internal/models"
	"github.com/Hardonian/FamilyBoard/internal/rules"
)

type Pipeline struct {
	store        *db.Store
	mimeParser   *mime.Parser
	nlParser     *parser.NaturalLanguageParser
	aiParser     *parser.LANAIClient
	dedupeEngine *dedupe.Engine
	policyEngine *rules.PolicyEngine
	defaultTZ    string
}

func NewPipeline(
	store *db.Store,
	mimeParser *mime.Parser,
	nlParser *parser.NaturalLanguageParser,
	aiParser *parser.LANAIClient,
	dedupeEngine *dedupe.Engine,
	policyEngine *rules.PolicyEngine,
	defaultTZ string,
) *Pipeline {
	if defaultTZ == "" {
		defaultTZ = "America/Toronto"
	}
	return &Pipeline{
		store:        store,
		mimeParser:   mimeParser,
		nlParser:     nlParser,
		aiParser:     aiParser,
		dedupeEngine: dedupeEngine,
		policyEngine: policyEngine,
		defaultTZ:    defaultTZ,
	}
}

// ProcessRawEmail executes the end-to-end ingestion pipeline on a single email.
func (p *Pipeline) ProcessRawEmail(ctx context.Context, raw mail.RawEmail, mailSourceID string) error {
	alreadyProcessed, err := p.store.IsMessageProcessed(ctx, raw.Provider, raw.ProviderMessageID)
	if err != nil {
		return fmt.Errorf("check message processed: %w", err)
	}
	if alreadyProcessed {
		return nil
	}

	msg := models.ProcessedMessage{
		Provider: raw.Provider, ProviderMessageID: raw.ProviderMessageID, MailSourceID: mailSourceID,
		ReceivedAt: raw.ReceivedAt, ContentHash: dedupe.ComputeContentHash(raw.RawMIME),
	}
	parsed, err := p.mimeParser.Parse(raw.RawMIME)
	if err != nil {
		msg.LastError = "MIME parsing failed"
		p.record(ctx, msg, "error")
		return err
	}
	cal, err := p.store.GetDefaultWriteCalendar(ctx)
	if err != nil {
		return fmt.Errorf("get default write calendar: %w", err)
	}
	items := p.extractCandidates(ctx, parsed, raw.ReceivedAt)
	if len(items) == 0 {
		p.record(ctx, msg, "ignored")
		return nil
	}

	trusted := p.trustedSender(ctx, parsed.Sender, raw.Sender)
	for i := range items {
		cand := withSource(items[i], raw, parsed, cal, time.Now())
		p.evaluate(ctx, &cand, trusted)
		p.persist(ctx, msg, &cand)
	}
	return nil
}

func withSource(c models.EventCandidate, raw mail.RawEmail, parsed *mime.ParsedMessage, cal *models.Calendar, now time.Time) models.EventCandidate {
	c.ID = fmt.Sprintf("cand-%d", now.UnixNano())
	c.CreatedAt = now
	c.State = models.CandidatePending
	c.SourceProvider = raw.Provider
	c.SourceAccount = raw.Sender
	c.SourceMessageID = raw.ProviderMessageID
	c.SourceSender = parsed.Sender
	c.SourceSubject = parsed.Subject
	if cal != nil {
		c.SuggestedCalendarID = cal.ID
	}
	return c
}

// The general ICS parser tolerates a missing calendar wrapper. Ingestion
// must not promote an incomplete attachment or fall back to its cover text.
func completeCalendar(part []byte) bool {
	part = bytes.TrimSpace(bytes.TrimPrefix(part, []byte("\xef\xbb\xbf")))
	first, _, _ := bytes.Cut(part, []byte("\n"))
	last := part[bytes.LastIndexByte(part, '\n')+1:]
	return bytes.EqualFold(bytes.TrimSpace(first), []byte("BEGIN:VCALENDAR")) &&
		bytes.EqualFold(bytes.TrimSpace(last), []byte("END:VCALENDAR"))
}

func calendarCandidates(parts [][]byte) ([]models.EventCandidate, bool) {
	var items []models.EventCandidate
	for _, part := range parts {
		if !completeCalendar(part) {
			return nil, false
		}
		cal, err := ics.Parse(part)
		if err != nil || cal == nil {
			return nil, false
		}
		for _, ev := range cal.Events {
			if ev.Status == "cancelled" {
				continue
			}
			items = append(items, models.EventCandidate{
				Title: ev.Summary, Description: ev.Description, Location: ev.Location,
				StartAt: ev.StartAt, EndAt: ev.EndAt, Timezone: ev.Timezone, AllDay: ev.AllDay,
				Confidence: 0.98, ParserMethod: "ics",
			})
		}
	}
	return items, true
}

func textCandidate(ev *parser.ParsedEvent, method string) models.EventCandidate {
	c := models.EventCandidate{
		Title: ev.Title, Location: ev.Location, StartAt: ev.StartAt, EndAt: ev.EndAt,
		Timezone: ev.Timezone, AllDay: ev.AllDay, Confidence: ev.Confidence, ParserMethod: method,
	}
	if method == "deterministic_nl" {
		c.Description = ev.Description
		c.AmbiguityReason = strings.Join(ev.AmbiguityReasons, "; ")
	}
	return c
}

func (p *Pipeline) extractCandidates(ctx context.Context, parsed *mime.ParsedMessage, received time.Time) []models.EventCandidate {
	items, valid := calendarCandidates(parsed.ICSContents)
	if !valid || len(items) > 0 || parsed.TextBody == "" {
		return items
	}
	ev, err := p.nlParser.Parse(parsed.TextBody, parsed.Subject, received)
	if err == nil && ev != nil && ev.Confidence >= 0.40 {
		return []models.EventCandidate{textCandidate(ev, "deterministic_nl")}
	}
	if p.aiParser != nil {
		ev, err = p.aiParser.Parse(ctx, parsed.TextBody, p.defaultTZ)
		if err == nil && ev != nil && ev.Confidence >= 0.60 {
			return []models.EventCandidate{textCandidate(ev, "lan_llm")}
		}
	}
	return nil
}

func (p *Pipeline) trustedSender(ctx context.Context, sender, providerSender string) bool {
	// Validate a single mailbox without broadening the existing allowlist match.
	address, err := netmail.ParseAddress(sender)
	if err != nil || (providerSender != "" && !strings.EqualFold(address.Address, providerSender)) {
		return false
	}
	trusted, err := p.policyEngine.IsSenderTrusted(ctx, sender)
	return err == nil && trusted
}

func (p *Pipeline) evaluate(ctx context.Context, c *models.EventCandidate, trusted bool) {
	result, err := p.dedupeEngine.CheckEventDuplicate(ctx, c.SuggestedCalendarID, "", c.Title, c.StartAt)
	duplicate := result != nil && result.IsDuplicate
	if err != nil || result == nil {
		c.AmbiguityReason = "duplicate check unavailable"
	}
	if strings.TrimSpace(c.Title) == "" || !c.EndAt.After(c.StartAt) {
		c.AmbiguityReason = "invalid event details"
	}
	state, reason := p.policyEngine.Evaluate(c, trusted, duplicate)
	c.State = state
	if duplicate {
		c.AmbiguityReason = result.Reason
	} else if state == models.CandidatePending && reason != "" {
		if c.AmbiguityReason != "" {
			c.AmbiguityReason += "; "
		}
		c.AmbiguityReason += reason
	}
}

func (p *Pipeline) record(ctx context.Context, msg models.ProcessedMessage, state string) {
	msg.ID = fmt.Sprintf("msg-%d", time.Now().UnixNano())
	msg.ProcessingState = state
	if state != "error" {
		msg.ParserVersion = "1.0"
	}
	if err := p.store.RecordProcessedMessage(ctx, &msg); err != nil {
		slog.Warn("Failed to record message outcome")
	}
}

func (p *Pipeline) persist(ctx context.Context, msg models.ProcessedMessage, cand *models.EventCandidate) {
	if err := p.store.CreateEventCandidate(ctx, cand); err != nil {
		slog.Warn("Failed to persist event candidate", "cand_id", cand.ID)
		return
	}
	msg.CandidateID = &cand.ID
	if cand.State == models.CandidateAutoApproved && cand.SuggestedCalendarID != "" {
		msg.EventID = p.publish(ctx, cand)
	}
	p.record(ctx, msg, "processed")
}

func localEventFor(cand *models.EventCandidate, now time.Time) *models.Event {
	eventID := fmt.Sprintf("evt-local-%d", now.UnixNano())
	return &models.Event{
		ID:             eventID,
		Provider:       "google",
		CalendarID:     cand.SuggestedCalendarID,
		Title:          cand.Title,
		Description:    cand.Description,
		Location:       cand.Location,
		StartAt:        cand.StartAt,
		EndAt:          cand.EndAt,
		Timezone:       cand.Timezone,
		AllDay:         cand.AllDay,
		Status:         "confirmed",
		Source:         "email_candidate",
		LocalCreatedAt: now,
		LocalUpdatedAt: now,
	}
}

func (p *Pipeline) publish(ctx context.Context, cand *models.EventCandidate) *string {
	now := time.Now()
	localEvent := localEventFor(cand, now)
	if err := p.store.UpsertEvent(ctx, localEvent); err != nil {
		return nil
	}
	eventID := localEvent.ID
	eventJSON, err := json.Marshal(localEvent)
	if err != nil {
		return &eventID
	}
	mutation := &models.MutationQueueItem{
		ID:             fmt.Sprintf("mut-%d", time.Now().UnixNano()),
		Operation:      "create",
		Provider:       "google",
		CalendarID:     cand.SuggestedCalendarID,
		LocalEventID:   eventID,
		Payload:        string(eventJSON),
		IdempotencyKey: fmt.Sprintf("idemp-mail-%s", cand.ID),
		AttemptCount:   0,
		NextAttemptAt:  now,
		State:          models.QueuePending,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	if err := p.store.EnqueueMutation(ctx, mutation); err != nil {
		slog.Warn("Failed to enqueue approved event")
	}
	return &eventID
}
