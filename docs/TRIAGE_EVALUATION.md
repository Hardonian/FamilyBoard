# Email triage evaluation

The email ingestion pipeline (`internal/candidates/pipeline.go`) makes one
triage decision per message before anything is written: does this message
produce an event candidate, or is it ignored? This page records a small,
deterministic evaluation of that decision on a fixed labelled fixture so the
behaviour is visible instead of assumed.

## How to run

```bash
go test ./tests/unit -run TestCandidates_TriageEvaluationFixture -v
```

The test uses the real `candidates.NewPipeline` with the deterministic natural
language parser, a fresh migrated SQLite database, a single default-writable
calendar, and a fixed `ReceivedAt` of `2026-09-01T09:00:00Z` so relative dates
("Wednesday", "next Tuesday") resolve identically on every run. The optional
LAN AI fallback is disabled; this measures the deterministic path only.

## Fixture and measured results (14 cases)

Ground truth was labelled by hand before looking at parser output: positive
means the message invites the household to a scheduled event.

| Metric | Value |
| --- | --- |
| Cases | 14 (8 event, 6 not-event) |
| True positives | 7 |
| False positives | 3 |
| False negatives | 1 |
| True negatives | 3 |
| Precision | 0.700 (7 / 10) |
| Recall | 0.875 (7 / 8) |
| Detected events auto-approved without review | 4 of 7 |

The test asserts only regression floors (`precision >= 0.65`, `recall >= 0.80`),
which sit below the measured values. The numbers above are the output of the
test run on 2026-12-21 (Go 1.26.12, Linux x86_64); they are not a benchmark of
general accuracy on real mail.

## Reviewed edge cases

| Case | Outcome | Reviewed finding |
| --- | --- | --- |
| `evt-explicit-date-time` | detected, auto-approved | `September 18 at 6 PM` → candidate and local event, as intended. |
| `evt-explicit-date-range` | detected, pending | Time range with no meridiem infers `pm` and records an ambiguity reason, so the candidate waits for review. Conservative and correct in spirit. |
| `evt-relative-weekday-location` | detected, auto-approved | Weekday + `5pm` + location reaches confidence 0.90. |
| `evt-explicit-all-day` | detected, auto-approved | Date with no time becomes an all-day event. |
| `evt-next-weekday` | detected, pending | `next Tuesday at 3pm` scores 0.85, below the 0.90 auto-approval threshold. |
| `evt-noon` | detected, pending | `Friday at noon` resolves to 12:00 but carries an ambiguity reason and stays pending. |
| `evt-year-rollover` | detected, auto-approved | `January 10` in a September message rolls to the following year. |
| `evt-ics-invite` | **not detected** | A standard `Content-Transfer-Encoding: base64` `text/calendar` attachment is not decoded by `internal/mail/mime`; the raw base64 text fails `ics.Parse`, so the invite is dropped. Real invites are commonly base64-encoded. **Known gap — follow-up needed.** |
| `neg-order-shipped` | ignored | No date, no candidate. |
| `neg-newsletter-date` | **false positive, auto-approved** | A promotion mentioning `before September 18` is read as an all-day event from a trusted sender and auto-approved. Date-first parsing cannot tell promotions from invitations. |
| `neg-casual-weekday` | **false positive, pending** | `see you Sunday!` produces a pending candidate. Low cost (needs review) but noisy. |
| `neg-invoice` | ignored | No date, no candidate. |
| `neg-time-only` | ignored | A time range without a date is rejected rather than invented. |
| `neg-bill-deadline` | **false positive, auto-approved** | `pay the water bill by October 5` is read as an all-day event and auto-approved because the sender is trusted. |

## What this means

- Recall on clear invitation-style messages is good: every message that names a
  date plus a time (or an explicit date) produced a candidate.
- Precision is limited by date-bearing non-events (promotions, deadlines). Two
  of the three false positives were **auto-approved** because the sender was
  trusted and the parsed confidence was 0.90; auto-approval currently has no
  notion of message intent beyond date/time extraction.
- Base64-encoded `text/calendar` attachments are silently skipped. Sending
  invites as `7bit`/inline calendar parts works; standard base64 attachments do
  not, until the MIME parser decodes `Content-Transfer-Encoding`.
- The fixture is intentionally small and deterministic, so it doubles as a
  regression guard rather than a quality score.
