package mail

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mars-mail/mars/internal/config"
)

func TestComputeBackoff(t *testing.T) {
	policy := config.RetryPolicy{
		MaxRetries:       4,
		InitialBackoffMs: 500,
		MaxBackoffMs:     3000,
		Multiplier:       2.0,
	}

	if got := ComputeBackoff(0, policy); got != 0 {
		t.Fatalf("expected 0 for attempt 0, got %v", got)
	}
	if got := ComputeBackoff(1, policy); got != 500*time.Millisecond {
		t.Fatalf("expected 500ms for attempt 1, got %v", got)
	}
	if got := ComputeBackoff(2, policy); got != 1000*time.Millisecond {
		t.Fatalf("expected 1000ms for attempt 2, got %v", got)
	}
	if got := ComputeBackoff(4, policy); got != 3000*time.Millisecond {
		t.Fatalf("expected cap 3000ms for attempt 4, got %v", got)
	}
}

func TestRunSyncWithOptions_MissingCredentialsSurfacesErrorAndLogs(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Incoming.Username = ""
	cfg.Incoming.Password = ""

	ch := make(chan ProgressEvent, 16)
	var logs []string
	err := RunSyncWithOptions(context.Background(), cfg, nil, ch, SyncOptions{
		Debug: true,
		LogFunc: func(line string) {
			logs = append(logs, line)
		},
	})
	close(ch)

	if err == nil {
		t.Fatal("expected error when incoming username/password are missing")
	}
	if !strings.Contains(err.Error(), "username") {
		t.Fatalf("expected username validation error, got: %v", err)
	}
	if len(logs) == 0 {
		t.Fatal("expected debug LogFunc to receive diagnostic log lines")
	}
	var sawDoneErr bool
	for ev := range ch {
		if ev.Done && ev.Err != nil {
			sawDoneErr = true
		}
	}
	if !sawDoneErr {
		t.Fatal("expected Done ProgressEvent with Err set")
	}
}

func TestDefaultReplyDelayAndCancellation(t *testing.T) {
	if DefaultReplyDelay != 5*time.Second {
		t.Fatalf("expected DefaultReplyDelay to be 5s, got %v", DefaultReplyDelay)
	}
	if DefaultFetchNewLimit != 200 {
		t.Fatalf("expected DefaultFetchNewLimit to be 200, got %d", DefaultFetchNewLimit)
	}

	// Verify waitReplyDelay respects ctx cancellation immediately without waiting full delay.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := waitReplyDelay(ctx, 5*time.Second, 1, 3, "alice@example.com", 42, nil, SyncOptions{})
	if err == nil {
		t.Fatal("expected context cancellation error from waitReplyDelay")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected fast cancellation under 1s, took %v", elapsed)
	}
}
