package marc

import "testing"

func TestSlugify(t *testing.T) {
	if got := Slugify("Support & Billing SLA!"); got != "support-billing-sla" {
		t.Fatalf("unexpected slug: %s", got)
	}
	if got := Slugify("   "); got != "marc-rule" {
		t.Fatalf("expected fallback slug, got: %s", got)
	}
}

func TestMatches(t *testing.T) {
	m := &MARC{
		Name:            "Support Triage",
		Enabled:         true,
		MatchMode:       "any",
		Keywords:        []string{"billing", "invoice"},
		ExcludeKeywords: []string{"unsubscribe", "mailer-daemon"},
	}

	if !m.Matches("Invoice #1042 question", "Can you verify VAT?") {
		t.Fatal("expected match on invoice keyword")
	}
	if m.Matches("Invoice digest", "Click unsubscribe below") {
		t.Fatal("expected exclusion keyword to prevent match")
	}

	m.MatchMode = "all"
	if m.Matches("Invoice #1042", "General inquiry") {
		t.Fatal("expected match_mode=all to require both billing and invoice")
	}
	if !m.Matches("Billing & Invoice", "Checking payment") {
		t.Fatal("expected match_mode=all to match when all keywords present")
	}
}

func TestMatches_DefaultsToAllAndWordBoundaries(t *testing.T) {
	m := &MARC{
		Name:     "Partnership Art",
		Enabled:  true,
		Keywords: []string{"art", "hi"},
	}

	if m.EffectiveMatchMode() != "all" {
		t.Fatalf("expected empty match_mode to default to all, got %s", m.EffectiveMatchMode())
	}

	// Substrings in "multipart" / "this" and MIME/HTML headers must NOT match.
	rawMIME := "Content-Type: multipart/alternative; boundary=abc123\n<html><body>This message has nothing relevant.</body></html>"
	if m.Matches("Weekly update", rawMIME) {
		t.Fatal("expected MIME/HTML substrings not to match keywords art/hi")
	}

	// Partial match (only "hi", missing "art") must NOT match when mode defaults to all.
	if matched, hits, missing, _ := m.Evaluate("Hi team", "Quick question"); matched || len(hits) != 1 || len(missing) != 1 {
		t.Fatalf("expected partial match to fail in default all mode, got matched=%v hits=%v missing=%v", matched, hits, missing)
	}

	// Both keywords present as whole words must match.
	if !m.Matches("Hi team", "Let's discuss the art commission.") {
		t.Fatal("expected match when all keywords are present as whole words")
	}
}

func TestFormatReplySubject(t *testing.T) {
	m := &MARC{Name: "Default"}
	if got := m.EffectiveReplySubjectPrefix(); got != "RE: " {
		t.Fatalf("expected default prefix 'RE: ', got %q", got)
	}
	if got := m.FormatReplySubject("Invoice #42"); got != "RE: Invoice #42" {
		t.Fatalf("expected 'RE: Invoice #42', got %q", got)
	}
	if got := m.FormatReplySubject("Re: Invoice #42"); got != "RE: Invoice #42" {
		t.Fatalf("expected deduped 'RE: Invoice #42', got %q", got)
	}

	m.ReplySubjectPrefix = "[Support] "
	if got := m.FormatReplySubject("Help"); got != "[Support] Help" {
		t.Fatalf("expected '[Support] Help', got %q", got)
	}

	m.ReplySubjectPrefix = "Ack: {subject}"
	if got := m.FormatReplySubject("Help"); got != "Ack: Help" {
		t.Fatalf("expected 'Ack: Help', got %q", got)
	}

	m.ReplySubject = "Received: {subject}"
	if got := m.FormatReplySubject("Order 9"); got != "Received: Order 9" {
		t.Fatalf("expected template subject, got %q", got)
	}
}

func TestMatches_CaseInsensitive(t *testing.T) {
	m := &MARC{
		Name:            "Case Insensitive Billing",
		Enabled:         true,
		MatchMode:       "all",
		Keywords:        []string{"INVOICE", "Urgent Support"},
		ExcludeKeywords: []string{"NO-REPLY", "Unsubscribe"},
	}

	if !m.Matches("invoice #902", "We need urgent support right away.") {
		t.Fatal("expected uppercase keywords to match lowercase subject/body")
	}
	if !m.Matches("InVoIcE #902", "URGENT SUPPORT needed.") {
		t.Fatal("expected mixed-case subject/body to match case-insensitively")
	}
	if m.Matches("INVOICE #902", "URGENT SUPPORT - click UNSUBSCRIBE below") {
		t.Fatal("expected uppercase UNSUBSCRIBE in body to match lowercase/mixed ExcludeKeywords")
	}
}
