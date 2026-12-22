package unit_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hardonian/FamilyBoard/internal/candidates"
	"github.com/Hardonian/FamilyBoard/internal/db"
	"github.com/Hardonian/FamilyBoard/internal/dedupe"
	"github.com/Hardonian/FamilyBoard/internal/mail"
	"github.com/Hardonian/FamilyBoard/internal/mail/mime"
	"github.com/Hardonian/FamilyBoard/internal/mail/parser"
	"github.com/Hardonian/FamilyBoard/internal/models"
	"github.com/Hardonian/FamilyBoard/internal/rules"
)

// triageFixture is a small, deterministic labelled sample set for the
// email -> event-candidate triage decision in internal/candidates/pipeline.go.
//
// Ground truth ("Event") is a human judgement made once, before looking at
// parser output: true means the message invites the household to a scheduled
// event; false means it is ordinary mail (promotion, receipt, status note,
// bill/deadline, casual mention of a day) that should not become a candidate.
// ReceivedAt is fixed so that relative dates ("Wednesday", "next Tuesday")
// resolve identically on every run.
type triageFixture struct {
	ID      string
	Subject string
	Body    string
	Event   bool
	Note    string
}

var triageFixtureCases = []triageFixture{
	{
		ID:      "evt-explicit-date-time",
		Subject: "Soccer Schedule",
		Body:    "Soccer practice on September 18 at 6 PM.",
		Event:   true,
		Note:    "explicit month/day plus single time",
	},
	{
		ID:      "evt-explicit-date-range",
		Subject: "Reminder",
		Body:    "Dentist Sept 22 3:30-4:30",
		Event:   true,
		Note:    "explicit date plus time range",
	},
	{
		ID:      "evt-relative-weekday-location",
		Subject: "Swim lessons",
		Body:    "Swimming Wednesday 5pm at Community Centre",
		Event:   true,
		Note:    "relative weekday, meridiem time, location",
	},
	{
		ID:      "evt-explicit-all-day",
		Subject: "School Event",
		Body:    "School picture day October 2",
		Event:   true,
		Note:    "explicit date with no time -> all-day",
	},
	{
		ID:      "evt-next-weekday",
		Subject: "Dentist",
		Body:    "Dentist next Tuesday at 3pm",
		Event:   true,
		Note:    "explicit 'next' weekday with single time (confidence 0.85, below auto-approve)",
	},
	{
		ID:      "evt-noon",
		Subject: "Team party",
		Body:    "Team party on Friday at noon",
		Event:   true,
		Note:    "relative weekday with noon keyword",
	},
	{
		ID:      "evt-year-rollover",
		Subject: "Piano recital",
		Body:    "Piano recital January 10 at 4:00 PM",
		Event:   true,
		Note:    "date in the past rolls into the next year",
	},
	{
		ID:      "evt-ics-invite",
		Subject: "Invitation: Dentist App",
		Body:    "",
		Event:   true,
		Note:    "structured text/calendar attachment, bypasses the NL parser",
	},
	{
		ID:      "neg-order-shipped",
		Subject: "Your order has shipped",
		Body:    "Your order has shipped. Tracking number 12345. Delivery expected soon.",
		Event:   false,
		Note:    "transactional mail with no date",
	},
	{
		ID:      "neg-newsletter-date",
		Subject: "Weekly newsletter",
		Body:    "Fall sale: check out our new arrivals before September 18.",
		Event:   false,
		Note:    "promotion that mentions a date; hard negative for a date-first parser",
	},
	{
		ID:      "neg-casual-weekday",
		Subject: "Thanks!",
		Body:    "Lunch with grandma was great, see you Sunday!",
		Event:   false,
		Note:    "casual mention of a weekday with no event details; hard negative",
	},
	{
		ID:      "neg-invoice",
		Subject: "Invoice attached",
		Body:    "Please review the attached invoice for $45.00 and let us know if anything looks wrong.",
		Event:   false,
		Note:    "document request with no date",
	},
	{
		ID:      "neg-time-only",
		Subject: "Schedule change",
		Body:    "The meeting time is 3:30-4:30.",
		Event:   false,
		Note:    "time range without any date; parser must not invent one",
	},
	{
		ID:      "neg-bill-deadline",
		Subject: "Water bill",
		Body:    "Reminder: pay the water bill by October 5.",
		Event:   false,
		Note:    "deadline that mentions a date but is not an invitation to an event",
	},
}

// Regression floors only: they sit below the measured values (precision 0.700,
// recall 0.875 on the 14-case fixture; see docs/TRIAGE_EVALUATION.md) and exist
// to catch regressions, not to claim the deterministic triage is accurate.
const (
	minTriagePrecision = 0.65
	minTriageRecall    = 0.80
)

func buildPlainMIME(from, subject, body string, received time.Time) []byte {
	var sb strings.Builder
	sb.WriteString("From: " + from + "\r\n")
	sb.WriteString("To: family@example.com\r\n")
	sb.WriteString("Subject: " + subject + "\r\n")
	sb.WriteString("Date: " + received.Format(time.RFC1123Z) + "\r\n")
	sb.WriteString("MIME-Version: 1.0\r\n")
	sb.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	sb.WriteString("\r\n")
	sb.WriteString(body)
	return []byte(sb.String())
}

func buildICSMIME(from, subject string, received time.Time) []byte {
	ics := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"METHOD:REQUEST\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:fixture-dentist-20260922@familyboard.local\r\n" +
		"DTSTART;TZID=America/Toronto:20260922T153000\r\n" +
		"DTEND;TZID=America/Toronto:20260922T163000\r\n" +
		"SUMMARY:Dentist App\r\n" +
		"LOCATION:City Dental Clinic\r\n" +
		"STATUS:CONFIRMED\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	var sb strings.Builder
	sb.WriteString("From: " + from + "\r\n")
	sb.WriteString("To: family@example.com\r\n")
	sb.WriteString("Subject: " + subject + "\r\n")
	sb.WriteString("Date: " + received.Format(time.RFC1123Z) + "\r\n")
	sb.WriteString("MIME-Version: 1.0\r\n")
	sb.WriteString("Content-Type: multipart/mixed; boundary=\"fixture-boundary\"\r\n")
	sb.WriteString("\r\n")
	sb.WriteString("--fixture-boundary\r\n")
	sb.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	sb.WriteString("\r\n")
	sb.WriteString("See attached invitation.\r\n")
	sb.WriteString("--fixture-boundary\r\n")
	sb.WriteString("Content-Type: text/calendar; method=REQUEST; name=\"invite.ics\"\r\n")
	sb.WriteString("Content-Transfer-Encoding: base64\r\n")
	sb.WriteString("Content-Disposition: attachment; filename=\"invite.ics\"\r\n")
	sb.WriteString("\r\n")
	sb.WriteString(base64.StdEncoding.EncodeToString([]byte(ics)))
	sb.WriteString("\r\n--fixture-boundary--\r\n")
	return []byte(sb.String())
}

// TestCandidates_TriageEvaluationFixture runs the real ProcessRawEmail pipeline
// over the labelled fixture and reports measured precision/recall for the
// "creates at least one candidate" decision. It also records how many of the
// labelled events were auto-approved without human review.
func TestCandidates_TriageEvaluationFixture(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "triage-eval-*")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	database, err := db.Open(filepath.Join(tmpDir, "test.db"), 5000, 2, 1)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()

	ctx := context.Background()
	if err := db.Migrate(ctx, database); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	store := db.NewStore(database)

	if err := store.UpsertOAuthAccount(ctx, &models.OAuthAccount{
		ID:                "acc-triage",
		PersonID:          "person-1",
		Provider:          "google",
		ProviderAccountID: "g-triage",
		VerifiedEmail:     "alex@example.com",
		Scopes:            "cal",
		ExpiresAt:         time.Now().Add(time.Hour),
		Status:            "active",
	}); err != nil {
		t.Fatalf("upsert oauth account: %v", err)
	}
	if err := store.UpsertCalendar(ctx, &models.Calendar{
		ID:                 "cal-triage",
		OAuthAccountID:     "acc-triage",
		Provider:           "google",
		ProviderCalendarID: "p-cal-triage",
		Name:               "Family",
		Timezone:           "America/Toronto",
		EnabledForDisplay:  true,
		Writable:           true,
		DefaultWriteTarget: true,
	}); err != nil {
		t.Fatalf("upsert calendar: %v", err)
	}

	receivedAt := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC) // Tuesday
	pipeline := candidates.NewPipeline(
		store,
		mime.NewParser(1024*1024, 512*1024),
		parser.NewNaturalLanguageParser("America/Toronto"),
		nil, // AI fallback stays disabled: the evaluation covers the deterministic path only
		dedupe.NewEngine(store),
		rules.NewPolicyEngine(store, 0.90),
		"America/Toronto",
	)

	var truePos, falsePos, falseNeg, trueNeg int
	var autoApprovedEvents, detectedEvents int

	for i, tc := range triageFixtureCases {
		msgID := fmt.Sprintf("fixture-%02d-%s", i+1, tc.ID)
		rawMIME := buildPlainMIME("alex@example.com", tc.Subject, tc.Body, receivedAt)
		if strings.HasPrefix(tc.ID, "evt-ics") {
			rawMIME = buildICSMIME("alex@example.com", tc.Subject, receivedAt)
		}
		if err := pipeline.ProcessRawEmail(ctx, mail.RawEmail{
			Provider:          "google",
			ProviderMessageID: msgID,
			Sender:            "alex@example.com",
			Recipients:        []string{"family@example.com"},
			Subject:           tc.Subject,
			ReceivedAt:        receivedAt,
			RawMIME:           rawMIME,
		}, "mail-source-triage"); err != nil {
			t.Fatalf("case %s: ProcessRawEmail: %v", tc.ID, err)
		}

		all, err := store.ListCandidates(ctx, "", 200, 0)
		if err != nil {
			t.Fatalf("case %s: list candidates: %v", tc.ID, err)
		}
		var matched []models.EventCandidate
		for _, c := range all {
			if c.SourceMessageID == msgID {
				matched = append(matched, c)
			}
		}
		detected := len(matched) > 0

		switch {
		case tc.Event && detected:
			truePos++
		case !tc.Event && detected:
			falsePos++
		case tc.Event && !detected:
			falseNeg++
		default:
			trueNeg++
		}

		state := "none"
		title := ""
		if detected {
			state = string(matched[0].State)
			title = matched[0].Title
		}
		if tc.Event && detected {
			detectedEvents++
			if matched[0].State == models.CandidateAutoApproved {
				autoApprovedEvents++
			}
		}
		t.Logf("case=%-28s label_event=%-5v detected=%-5v state=%-13s title=%q note=%q",
			tc.ID, tc.Event, detected, state, title, tc.Note)
	}

	precision := 0.0
	if truePos+falsePos > 0 {
		precision = float64(truePos) / float64(truePos+falsePos)
	}
	recall := 0.0
	if truePos+falseNeg > 0 {
		recall = float64(truePos) / float64(truePos+falseNeg)
	}

	t.Logf("TRIAGE METRICS: cases=%d TP=%d FP=%d FN=%d TN=%d precision=%.3f recall=%.3f",
		len(triageFixtureCases), truePos, falsePos, falseNeg, trueNeg, precision, recall)
	if detectedEvents > 0 {
		t.Logf("AUTO-APPROVAL: %d of %d detected events were auto-approved without review",
			autoApprovedEvents, detectedEvents)
	}

	// The fixture labels must be balanced enough for the metric to mean
	// something: if someone changes labels, the counts above make it obvious.
	if truePos+falseNeg == 0 || truePos+falsePos == 0 {
		t.Fatalf("fixture degenerate: positives=%d predicted_positives=%d", truePos+falseNeg, truePos+falsePos)
	}
	if precision < minTriagePrecision {
		t.Errorf("triage precision %.3f below floor %.2f", precision, minTriagePrecision)
	}
	if recall < minTriageRecall {
		t.Errorf("triage recall %.3f below floor %.2f", recall, minTriageRecall)
	}
}
