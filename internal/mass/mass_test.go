package mass

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/mail"
)

func TestParseCSVAndBuildItems(t *testing.T) {
	raw := "\ufeffName,Email,Company,Role\n" +
		"Alice,alice@acme.com,Acme Corp,CTO\n" +
		"Bad Row,not-an-email,Foo Inc,VP\n" +
		"Dup Alice,ALICE@acme.com,Acme Corp,CTO\n" +
		"Bob,Bob <bob@beta.io>,Beta IO,Founder\n"

	data, err := ParseCSVReader("leads.csv", strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if data.SuggestedEmailCol != 1 {
		t.Fatalf("expected suggested email col 1, got %d", data.SuggestedEmailCol)
	}
	if got := CountValidEmails(data, 1); got != 2 {
		t.Fatalf("expected 2 unique valid emails, got %d", got)
	}

	// Only allow Name and Company (Role should NOT substitute if not selected).
	items, skipped, err := BuildItems(
		data,
		1,
		[]string{"Name", "Company"},
		"Intro for {{name}} at {{COMPANY}}",
		"Hi {{ Name }}, saw your work at {{company}} ({{role}}).",
	)
	if err != nil {
		t.Fatalf("build items: %v", err)
	}
	if skipped != 2 {
		t.Fatalf("expected 2 skipped (invalid + duplicate), got %d", skipped)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].Email != "alice@acme.com" || items[0].Subject != "Intro for Alice at Acme Corp" {
		t.Fatalf("unexpected item 0: %+v", items[0])
	}
	if items[0].Body != "Hi Alice, saw your work at Acme Corp ({{role}})." {
		t.Fatalf("expected unselected column placeholder to remain untouched, got %q", items[0].Body)
	}
	if items[1].Email != "bob@beta.io" {
		t.Fatalf("expected parsed angle-bracket email bob@beta.io, got %q", items[1].Email)
	}
}

func TestBuildItems_RequiresMandatoryEmailColumn(t *testing.T) {
	data, err := ParseCSVReader("test.csv", strings.NewReader("name,notes\nAlice,hi\n"))
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if data.SuggestedEmailCol != -1 {
		t.Fatalf("expected no suggested email col, got %d", data.SuggestedEmailCol)
	}
	if _, _, err := BuildItems(data, -1, []string{"name"}, "Subj", "Body"); err == nil {
		t.Fatal("expected error when mandatory email column is not set")
	}
	if _, _, err := BuildItems(data, 1, []string{"name"}, "Subj", "Body"); err == nil {
		t.Fatal("expected error when email column has no valid addresses")
	}
}

func TestRandomIntervalRangeAndCampaignExecution(t *testing.T) {
	if MinMassDelay != 1*time.Minute || MaxMassDelay != 2*time.Minute {
		t.Fatalf("expected 1m..2m bounds, got %v..%v", MinMassDelay, MaxMassDelay)
	}
	for i := 0; i < 50; i++ {
		d := RandomInterval(MinMassDelay, MaxMassDelay)
		if d < MinMassDelay || d > MaxMassDelay {
			t.Fatalf("random delay %v out of [1m, 2m] bounds", d)
		}
	}

	items := []MassItem{
		{RowNumber: 1, Email: "a@example.com", Subject: "S1", Body: "B1"},
		{RowNumber: 2, Email: "b@example.com", Subject: "S2", Body: "B2"},
		{RowNumber: 3, Email: "c@example.com", Subject: "S3", Body: "B3"},
	}

	var sent []string
	var delayCalls int
	ch := make(chan mail.ProgressEvent, 32)
	err := SendCampaign(context.Background(), config.SMTPConfig{}, nil, "leads.csv", items, ch, MassSendOptions{
		MinDelay: 2 * time.Millisecond,
		MaxDelay: 5 * time.Millisecond,
		DelayFunc: func(minD, maxD time.Duration) time.Duration {
			delayCalls++
			return RandomInterval(minD, maxD)
		},
		SendFunc: func(to, subject, body string) error {
			sent = append(sent, to)
			return nil
		},
	})
	close(ch)
	if err != nil {
		t.Fatalf("unexpected send campaign err: %v", err)
	}
	if len(sent) != 3 {
		t.Fatalf("expected 3 sent emails, got %v", sent)
	}
	if delayCalls != 2 {
		t.Fatalf("expected 2 inter-message delays for 3 emails, got %d", delayCalls)
	}
}
