package candidates_test

import (
	"errors"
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

func TestProcessRawEmail(t *testing.T) {
	const invite = "Content-Type: text/calendar\r\n\r\nBEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:Skating\r\nDTSTART:20260918T180000Z\r\nEND:VEVENT\r\nEND:VCALENDAR"
	const trusted = "From: family@localhost\r\n"
	for _, tc := range []struct {
		name, message, state, method string
		wantErr                      bool
	}{
		{"broken header", "broken\r\n\r\nbody", "error", "", true},
		{"oversize", strings.Repeat("x", 1025), "error", "", true},
		{"body limit", trusted + "\r\n" + strings.Repeat("x", 513), "error", "", true},
		{"multiple senders", trusted + trusted + invite, "error", "", true},
		{"incomplete multipart", trusted + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n" + invite + "\r\n--b\r\n", "error", "", true},
		{"malformed sender", "From: x@x@localhost\r\n" + invite, "processed", "ics", false},
		{"provider mismatch", trusted + invite, "processed", "ics", false},
		{"incomplete calendar", trusted + strings.TrimSuffix(invite, "END:VCALENDAR"), "ignored", "", false},
		{"reversed times", trusted + strings.Replace(invite, "END:VEVENT", "DTEND:20260918T170000Z\r\nEND:VEVENT", 1), "processed", "ics", false},
		{"missing sender", invite, "processed", "ics", false},
		{"empty body", "Subject: News\r\n\r\n", "ignored", "", false},
		{"review HTML", "From: visitor@example.org\r\nSubject: Café 🎵\r\nContent-Type: text/html\r\n\r\n<script>unsafe()</script><p>Soccer September 18 at 6 PM</p>", "processed", "deterministic_nl", false},
		{"cancelled", trusted + strings.Replace(invite, "SUMMARY", "STATUS:CANCELLED\r\nSUMMARY", 1), "ignored", "", false},
		{"approved", trusted + invite, "processed", "ics", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			database, err := db.Open(filepath.Join(t.TempDir(), "mail.db"), 5000, 2, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			if err := db.Migrate(ctx, database); err != nil {
				t.Fatal(err)
			}
			store := db.NewStore(database)
			if err := store.UpsertPerson(ctx, &models.Person{ID: "person-household-default", Email: "family@localhost", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			if err := store.EnsureDefaultHouseholdCalendar(ctx); err != nil {
				t.Fatal(err)
			}
			if err := store.UpsertMailSource(ctx, &models.MailSource{ID: "source", PersonID: "person-household-default", Provider: "gmail", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			p := candidates.NewPipeline(store, mime.NewParser(1024, 512), parser.NewNaturalLanguageParser("UTC"), nil, dedupe.NewEngine(store), rules.NewPolicyEngine(store, 0), "UTC")
			raw := mail.RawEmail{Provider: "gmail", ProviderMessageID: "one", ReceivedAt: time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC), RawMIME: []byte(tc.message)}
			if tc.name == "provider mismatch" {
				raw.Sender = "another@example.org"
			}
			err = p.ProcessRawEmail(ctx, raw, "source")
			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected processing result %v", err)
			}
			if (tc.name == "oversize" || tc.name == "body limit") && !errors.Is(err, mime.ErrMessageTooLarge) {
				t.Fatal("expected size rejection")
			}
			if err := p.ProcessRawEmail(ctx, raw, "source"); err != nil {
				t.Fatal(err)
			}
			var state string
			if err := database.QueryRow("SELECT processing_state FROM processed_messages WHERE provider_message_id='one'").Scan(&state); err != nil || state != tc.state {
				t.Fatalf("state %q, error %v", state, err)
			}
			wantWrites := 0
			wantState := models.CandidatePending
			if tc.name == "approved" {
				wantWrites = 1
				wantState = models.CandidateAutoApproved
			}
			for _, query := range []string{"SELECT COUNT(*) FROM events", "SELECT COUNT(*) FROM mutation_queue"} {
				var count int
				if err := database.QueryRow(query).Scan(&count); err != nil || count != wantWrites {
					t.Fatalf("%s got %d, error %v", query, count, err)
				}
			}
			list, err := store.ListCandidates(ctx, "", 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if tc.method == "" {
				if len(list) != 0 {
					t.Fatal("unexpected candidate")
				}
				return
			}
			if len(list) != 1 || list[0].State != wantState || list[0].ParserMethod != tc.method {
				t.Fatal("incorrect candidate count, policy or parser")
			}
			c := list[0]
			if tc.name == "review HTML" && (c.SourceSubject != "Café 🎵" || strings.Contains(c.Description+c.Title, "unsafe") || c.StartAt.Day() != 18) {
				t.Fatal("unexpected HTML extraction")
			}
		})
	}
}
