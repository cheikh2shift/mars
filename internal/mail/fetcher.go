package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net/smtp"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/knadh/go-pop3"
	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/marc"
	"github.com/mars-mail/mars/internal/store"
)

const (
	DefaultReplyDelay    = 5 * time.Second
	DefaultFetchNewLimit = 200
)

type ProgressEvent struct {
	Stage       string
	LogLine     string
	Current     int
	Total       int
	Percent     float64
	LastUID     uint32
	UIDValidity uint32
	Attempt     int
	BackoffFor  time.Duration
	Replied     int
	ScanResult  *ScanResult
	Done        bool
	Err         error
}

type SyncOptions struct {
	Debug      bool
	FullResync bool
	MaxFetch   int
	LogFunc    func(string)
}

type PendingReply struct {
	Rule            *marc.MARC
	Mailbox         string
	Message         Message
	ReplySubject    string
	MatchedKeywords []string
}

type ScanResult struct {
	TotalFetched   int
	TotalEvaluated int
	PendingReplies []PendingReply
	CursorUpdates  []store.FetchCursor
}

type SendOptions struct {
	Debug   bool
	Delay   time.Duration
	LogFunc func(string)
}

type Message struct {
	UID       uint32
	MessageID string
	From      string
	Subject   string
	Body      string
}

type folderSelectError struct {
	Mailbox string
	Err     error
}

func (e *folderSelectError) Error() string {
	return fmt.Sprintf("select mailbox %q: %v", e.Mailbox, e.Err)
}

func (e *folderSelectError) Unwrap() error { return e.Err }

func ComputeBackoff(attempt int, policy config.RetryPolicy) time.Duration {
	if attempt <= 0 {
		return 0
	}
	base := float64(policy.InitialBackoffMs) * math.Pow(policy.Multiplier, float64(attempt-1))
	if base > float64(policy.MaxBackoffMs) {
		base = float64(policy.MaxBackoffMs)
	}
	return time.Duration(base) * time.Millisecond
}

func emitProgress(ch chan<- ProgressEvent, ev ProgressEvent) {
	if ch != nil {
		ch <- ev
	}
}

func emitDebug(ch chan<- ProgressEvent, opts SyncOptions, stage string, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	if opts.LogFunc != nil {
		opts.LogFunc(line)
	}
	if opts.Debug {
		emitProgress(ch, ProgressEvent{
			Stage:   stage,
			LogLine: line,
		})
	} else if stage != "" {
		emitProgress(ch, ProgressEvent{
			Stage: stage,
		})
	}
}

func RunSyncWithBackoff(ctx context.Context, cfg config.Config, st *store.Store, progress chan<- ProgressEvent) error {
	return RunSyncWithOptions(ctx, cfg, st, progress, SyncOptions{})
}

func RunSyncWithOptions(ctx context.Context, cfg config.Config, st *store.Store, progress chan<- ProgressEvent, opts SyncOptions) error {
	res, err := scanWithRetry(ctx, cfg, st, progress, opts)
	if err != nil {
		return err
	}
	if len(res.PendingReplies) == 0 {
		doneStage := fmt.Sprintf("Scan complete · %d fetched · %d evaluated · 0 matching replies queued", res.TotalFetched, res.TotalEvaluated)
		emitDebug(progress, opts, doneStage, "%s", doneStage)
		emitProgress(progress, ProgressEvent{
			Stage:      doneStage,
			Current:    res.TotalFetched,
			Total:      res.TotalFetched,
			Percent:    100,
			ScanResult: res,
			Done:       true,
		})
		return nil
	}
	return SendPendingReplies(ctx, cfg.SMTP, st, res.PendingReplies, res.CursorUpdates, progress, SendOptions{
		Debug:   opts.Debug,
		Delay:   DefaultReplyDelay,
		LogFunc: opts.LogFunc,
	})
}

func ScanSyncWithOptions(ctx context.Context, cfg config.Config, st *store.Store, progress chan<- ProgressEvent, opts SyncOptions) (*ScanResult, error) {
	res, err := scanWithRetry(ctx, cfg, st, progress, opts)
	if err != nil {
		return nil, err
	}
	doneStage := fmt.Sprintf("Scan complete · %d fetched · %d evaluated · %d reply(ies) ready to review",
		res.TotalFetched, res.TotalEvaluated, len(res.PendingReplies))
	emitDebug(progress, opts, doneStage, "%s", doneStage)
	emitProgress(progress, ProgressEvent{
		Stage:      doneStage,
		Current:    res.TotalFetched,
		Total:      res.TotalFetched,
		Percent:    100,
		ScanResult: res,
		Done:       true,
	})
	return res, nil
}

func scanWithRetry(ctx context.Context, cfg config.Config, st *store.Store, progress chan<- ProgressEvent, opts SyncOptions) (*ScanResult, error) {
	if err := validateIncomingConfig(cfg); err != nil {
		emitDebug(progress, opts, "Config error: "+err.Error(), "ERROR config validation failed: %v", err)
		emitProgress(progress, ProgressEvent{Stage: "Scan failed: " + err.Error(), LogLine: "[config] " + err.Error(), Err: err, Done: true})
		return nil, err
	}

	var lastErr error
	for attempt := 0; attempt <= cfg.Retry.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := ComputeBackoff(attempt, cfg.Retry)
			stage := fmt.Sprintf("Retrying %s scan (attempt %d/%d) after error: %v", strings.ToUpper(string(cfg.Incoming.Protocol)), attempt, cfg.Retry.MaxRetries, lastErr)
			emitDebug(progress, opts, stage, "Retry %d/%d in %v (previous error: %v)", attempt, cfg.Retry.MaxRetries, delay, lastErr)
			select {
			case <-ctx.Done():
				emitProgress(progress, ProgressEvent{Stage: "Scan cancelled: " + ctx.Err().Error(), Err: ctx.Err(), Done: true})
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		res, err := scanOnce(ctx, cfg, st, progress, opts)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	errStage := "Scan failed: " + lastErr.Error()
	emitDebug(progress, opts, errStage, "FATAL scan aborted after retries: %v", lastErr)
	emitProgress(progress, ProgressEvent{Stage: errStage, LogLine: fmt.Sprintf("[%s] FATAL: %v", time.Now().Format("15:04:05"), lastErr), Err: lastErr, Done: true})
	return nil, lastErr
}

func validateIncomingConfig(cfg config.Config) error {
	if strings.TrimSpace(cfg.Incoming.Host) == "" {
		return errors.New("incoming mail host is empty (configure IMAP/POP3 in Settings)")
	}
	if cfg.Incoming.Port <= 0 {
		return fmt.Errorf("invalid incoming mail port %d", cfg.Incoming.Port)
	}
	if strings.TrimSpace(cfg.Incoming.Username) == "" {
		return errors.New("incoming mail username is empty (configure in Settings)")
	}
	if cfg.Incoming.Password == "" {
		return errors.New("incoming mail password is empty (configure in Settings)")
	}
	return nil
}

func scanOnce(ctx context.Context, cfg config.Config, st *store.Store, progress chan<- ProgressEvent, opts SyncOptions) (*ScanResult, error) {
	emitDebug(progress, opts, "Starting mail scan...", "Scan config: proto=%s host=%s:%d tls=%v user=%s mailbox=%s smtp=%s:%d",
		strings.ToUpper(string(cfg.Incoming.Protocol)), cfg.Incoming.Host, cfg.Incoming.Port, cfg.Incoming.UseTLS, cfg.Incoming.Username, cfg.Incoming.Mailbox, cfg.SMTP.Host, cfg.SMTP.Port)

	cacheStore, err := store.OpenCache()
	if err != nil {
		return nil, fmt.Errorf("open cache db: %w", err)
	}
	defer cacheStore.Close()

	records, err := st.ListMARCs()
	if err != nil {
		return nil, fmt.Errorf("list MARCs from sqlite: %w", err)
	}
	var activeMARCs []*marc.MARC
	var activeSlugs []string
	for _, r := range records {
		if !r.Enabled {
			continue
		}
		m, readErr := marc.ReadFile(r.FilePath)
		if readErr != nil {
			emitDebug(progress, opts, "", "WARNING failed reading MARC %s (%s): %v", r.Slug, r.FilePath, readErr)
			continue
		}
		activeMARCs = append(activeMARCs, m)
		activeSlugs = append(activeSlugs, m.Slug)
	}
	emitDebug(progress, opts, "", "Loaded %d MARC record(s), %d enabled: [%s]", len(records), len(activeMARCs), strings.Join(activeSlugs, ", "))

	protoStr := string(cfg.Incoming.Protocol)
	primaryMailbox := strings.TrimSpace(cfg.Incoming.Mailbox)
	if primaryMailbox == "" {
		primaryMailbox = "INBOX"
	}
	mailboxes := []string{primaryMailbox}
	if cfg.Incoming.Protocol == config.ProtocolIMAP {
		for _, sf := range []string{"[Gmail]/Spam", "Spam", "Junk", "Junk E-mail"} {
			found := false
			for _, m := range mailboxes {
				if strings.EqualFold(m, sf) {
					found = true
					break
				}
			}
			if !found {
				mailboxes = append(mailboxes, sf)
			}
		}
	}

	totalNew := 0
	totalEvaluated := 0
	var pending []PendingReply
	var cursorUpdates []store.FetchCursor
	queuedRecipients := make(map[string]struct{})

	for _, mbox := range mailboxes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		isPrimary := strings.EqualFold(mbox, primaryMailbox)

		minLastUID := uint32(0)
		var refCursor store.FetchCursor
		if opts.FullResync {
			emitDebug(progress, opts, "", "Full resync requested for %q: ignoring stored LastUID cursor", mbox)
		} else if len(activeMARCs) > 0 {
			minLastUID = ^uint32(0)
			for _, rule := range activeMARCs {
				cur, _ := st.GetCursor(rule.Slug, protoStr, cfg.Incoming.Host, mbox)
				if cur.LastUID < minLastUID {
					minLastUID = cur.LastUID
					refCursor = cur
				}
			}
		} else {
			refCursor, _ = st.GetCursor("default", protoStr, cfg.Incoming.Host, mbox)
			minLastUID = refCursor.LastUID
		}

		stage := fmt.Sprintf("Scanning %s %s:%d/%s (UID > %d)", strings.ToUpper(protoStr), cfg.Incoming.Host, cfg.Incoming.Port, mbox, minLastUID)
		emitDebug(progress, opts, stage, "Scanning mailbox %q (primary=%v minLastUID=%d uidValidity=%d)", mbox, isPrimary, minLastUID, refCursor.UIDValidity)

		var fetched []Message
		newMaxUID := minLastUID
		newUIDValidity := refCursor.UIDValidity
		var fetchErr error

		switch cfg.Incoming.Protocol {
		case config.ProtocolPOP3:
			if !isPrimary {
				continue
			}
			fetched, newMaxUID, fetchErr = fetchPOP3Incremental(ctx, cfg, minLastUID, refCursor.LastMessageID, progress, opts)
		default:
			fetched, newMaxUID, newUIDValidity, fetchErr = fetchIMAPIncrementalWithMailbox(ctx, cfg, minLastUID, refCursor.UIDValidity, mbox, progress, opts)
		}

		if fetchErr != nil {
			var selErr *folderSelectError
			if !isPrimary && errors.As(fetchErr, &selErr) {
				emitDebug(progress, opts, "", "Skipping optional folder %q: %v", mbox, selErr.Err)
				continue
			}
			return nil, fetchErr
		}

		for _, msg := range fetched {
			if putErr := cacheStore.Put(protoStr, cfg.Incoming.Host, mbox, store.CachedMessage{
				Protocol:  protoStr,
				Host:      cfg.Incoming.Host,
				Mailbox:   mbox,
				UID:       msg.UID,
				MessageID: msg.MessageID,
				From:      msg.From,
				Subject:   msg.Subject,
				Body:      msg.Body,
			}); putErr != nil {
				emitDebug(progress, opts, "", "WARNING failed caching UID %d from %q: %v", msg.UID, mbox, putErr)
			}
		}
		totalNew += len(fetched)
		emitDebug(progress, opts, "", "Mailbox %q fetched %d new message(s), maxUID=%d, uidValidity=%d", mbox, len(fetched), newMaxUID, newUIDValidity)

		if len(activeMARCs) == 0 {
			refCursor.LastUID = newMaxUID
			refCursor.UIDValidity = newUIDValidity
			if len(fetched) > 0 && fetched[len(fetched)-1].MessageID != "" {
				refCursor.LastMessageID = fetched[len(fetched)-1].MessageID
			}
			_ = st.SaveCursor(refCursor)
			emitDebug(progress, opts, "", "No enabled MARCs; updated default cursor for %q to UID %d", mbox, newMaxUID)
			continue
		}

		// Evaluate each active MARC rule against cached messages after ruleCursor.LastUID.
		for _, rule := range activeMARCs {
			ruleCursor, _ := st.GetCursor(rule.Slug, protoStr, cfg.Incoming.Host, mbox)
			if opts.FullResync {
				ruleCursor.LastUID = 0
				ruleCursor.LastMessageID = ""
			}
			if ruleCursor.UIDValidity != 0 && newUIDValidity != 0 && ruleCursor.UIDValidity != newUIDValidity {
				emitDebug(progress, opts, "", "UIDValidity changed for %s@%s (%d -> %d); resetting rule cursor", rule.Slug, mbox, ruleCursor.UIDValidity, newUIDValidity)
				ruleCursor.LastUID = 0
				ruleCursor.UIDValidity = newUIDValidity
			}

			cachedMsgs, listErr := cacheStore.ListAfterUID(protoStr, cfg.Incoming.Host, mbox, ruleCursor.LastUID)
			if listErr != nil {
				return nil, fmt.Errorf("query cached messages for %s@%s: %w", rule.Slug, mbox, listErr)
			}
			if !opts.FullResync && opts.MaxFetch > 0 && len(cachedMsgs) > opts.MaxFetch {
				emitDebug(progress, opts, "", "Fetch New evaluation for rule %q on %q capped to latest %d of %d cached message(s)", rule.Slug, mbox, opts.MaxFetch, len(cachedMsgs))
				cachedMsgs = cachedMsgs[len(cachedMsgs)-opts.MaxFetch:]
			}
			emitDebug(progress, opts, "", "Evaluating rule %q against %d cached message(s) in %q (after UID %d)", rule.Slug, len(cachedMsgs), mbox, ruleCursor.LastUID)

			ruleMaxUID := ruleCursor.LastUID
			var lastMsgID string
			ruleQueued := 0

			for i, cm := range cachedMsgs {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				msg := Message{
					UID:       cm.UID,
					MessageID: cm.MessageID,
					From:      cm.From,
					Subject:   cm.Subject,
					Body:      cm.Body,
				}
				if msg.UID > ruleMaxUID {
					ruleMaxUID = msg.UID
				}
				if msg.MessageID != "" {
					lastMsgID = msg.MessageID
				}
				totalEvaluated++

				pct := float64(i+1) / float64(len(cachedMsgs)) * 100
				emitProgress(progress, ProgressEvent{
					Stage:       fmt.Sprintf("[%s@%s] Scanning UID %d (%s)", rule.Slug, mbox, msg.UID, msg.Subject),
					Current:     i + 1,
					Total:       len(cachedMsgs),
					Percent:     pct,
					LastUID:     msg.UID,
					UIDValidity: newUIDValidity,
					Replied:     len(pending),
				})

				if isSelfOrAutomatedSender(cfg, msg.From) {
					emitDebug(progress, opts, "", "Skipping UID %d (%q): self or automated sender", msg.UID, msg.From)
					continue
				}

				matched, hits, missing, excludedBy := rule.Evaluate(msg.Subject, msg.Body)
				if !matched {
					if excludedBy != "" {
						emitDebug(progress, opts, "", "Rule %q excluded UID %d by keyword %q (from=%q subject=%q)", rule.Slug, msg.UID, excludedBy, msg.From, msg.Subject)
					} else {
						emitDebug(progress, opts, "", "Rule %q (mode=%s) NO MATCH UID %d: matched=%v missing=%v (from=%q subject=%q)", rule.Slug, rule.EffectiveMatchMode(), msg.UID, hits, missing, msg.From, msg.Subject)
					}
					continue
				}

				emitDebug(progress, opts, "", "Rule %q (mode=%s) MATCHED UID %d: hits=%v (from=%q subject=%q)", rule.Slug, rule.EffectiveMatchMode(), msg.UID, hits, msg.From, msg.Subject)
				already, _ := st.WasReplied(rule.Slug, msg.From, rule.CooldownHours)
				if already {
					emitDebug(progress, opts, "", "Skipping reply to %q for UID %d: cooldown (%dh) active", msg.From, msg.UID, rule.CooldownHours)
					continue
				}

				dedupKey := rule.Slug + "|" + extractEmailAddress(msg.From)
				if _, seen := queuedRecipients[dedupKey]; seen {
					emitDebug(progress, opts, "", "Deduplicating UID %d (%q): already queued for rule %q", msg.UID, msg.From, rule.Slug)
					continue
				}
				queuedRecipients[dedupKey] = struct{}{}

				pending = append(pending, PendingReply{
					Rule:            rule,
					Mailbox:         mbox,
					Message:         msg,
					ReplySubject:    rule.FormatReplySubject(msg.Subject),
					MatchedKeywords: hits,
				})
				ruleQueued++
			}

			if newMaxUID > ruleMaxUID {
				ruleMaxUID = newMaxUID
			}
			ruleCursor.LastUID = ruleMaxUID
			ruleCursor.UIDValidity = newUIDValidity
			if lastMsgID != "" {
				ruleCursor.LastMessageID = lastMsgID
			}
			if ruleQueued == 0 {
				_ = st.SaveCursor(ruleCursor)
			} else {
				cursorUpdates = append(cursorUpdates, ruleCursor)
			}
		}
	}

	return &ScanResult{
		TotalFetched:   totalNew,
		TotalEvaluated: totalEvaluated,
		PendingReplies: pending,
		CursorUpdates:  cursorUpdates,
	}, nil
}

func CommitCursorsForSlugs(st *store.Store, cursors []store.FetchCursor, slugs map[string]bool) {
	if st == nil || len(cursors) == 0 {
		return
	}
	for _, c := range cursors {
		if len(slugs) == 0 || slugs[c.MarcSlug] {
			_ = st.SaveCursor(c)
		}
	}
}

func SendPendingReplies(ctx context.Context, smtpCfg config.SMTPConfig, st *store.Store, items []PendingReply, cursorUpdates []store.FetchCursor, progress chan<- ProgressEvent, opts SendOptions) error {
	delay := opts.Delay
	if delay <= 0 {
		delay = DefaultReplyDelay
	}
	syncOpts := SyncOptions{Debug: opts.Debug, LogFunc: opts.LogFunc}
	total := len(items)
	if total == 0 {
		emitProgress(progress, ProgressEvent{Stage: "No queued replies to send", Percent: 100, Done: true})
		return nil
	}

	sent := 0
	var replyErrs []string
	dispatchedSlugs := make(map[string]bool)

	for i, item := range items {
		if ctx.Err() != nil {
			err := ctx.Err()
			emitProgress(progress, ProgressEvent{
				Stage:   fmt.Sprintf("Sending cancelled after %d/%d reply(ies)", sent, total),
				Current: sent,
				Total:   total,
				Percent: float64(sent) / float64(total) * 100,
				Replied: sent,
				Done:    true,
				Err:     err,
			})
			return err
		}

		if i > 0 {
			if err := waitReplyDelay(ctx, delay, i, total, item.Message.From, item.Message.UID, progress, syncOpts); err != nil {
				emitProgress(progress, ProgressEvent{
					Stage:   fmt.Sprintf("Sending cancelled after %d/%d reply(ies)", sent, total),
					Current: sent,
					Total:   total,
					Percent: float64(sent) / float64(total) * 100,
					Replied: sent,
					Done:    true,
					Err:     err,
				})
				return err
			}
		}

		stage := fmt.Sprintf("Sending reply %d/%d (%s) to %s...", i+1, total, item.Rule.Slug, item.Message.From)
		emitDebug(progress, syncOpts, stage, "Sending SMTP reply %d/%d for %q to %q via %s:%d (subject=%q)",
			i+1, total, item.Rule.Slug, item.Message.From, smtpCfg.Host, smtpCfg.Port, item.ReplySubject)
		emitProgress(progress, ProgressEvent{
			Stage:   stage,
			Current: i,
			Total:   total,
			Percent: float64(i) / float64(total) * 100,
			LastUID: item.Message.UID,
			Replied: sent,
		})

		if err := sendSMTPReply(smtpCfg, item.Message, item.Rule); err != nil {
			errMsg := fmt.Sprintf("SMTP send failed for UID %d (%s): %v", item.Message.UID, item.Message.From, err)
			emitDebug(progress, syncOpts, errMsg, "ERROR %s", errMsg)
			replyErrs = append(replyErrs, errMsg)
			continue
		}

		if st != nil {
			_ = st.LogReply(item.Rule.Slug, item.Message.From, item.Message.UID)
		}
		dispatchedSlugs[item.Rule.Slug] = true
		sent++
		emitDebug(progress, syncOpts, "", "SMTP reply %d/%d sent cleanly to %q (UID %d)", i+1, total, item.Message.From, item.Message.UID)
		emitProgress(progress, ProgressEvent{
			Stage:   fmt.Sprintf("Sent %d/%d to %s", sent, total, item.Message.From),
			Current: i + 1,
			Total:   total,
			Percent: float64(i+1) / float64(total) * 100,
			LastUID: item.Message.UID,
			Replied: sent,
		})
	}

	if len(replyErrs) > 0 {
		err := fmt.Errorf("%d SMTP reply error(s); first: %s", len(replyErrs), replyErrs[0])
		emitProgress(progress, ProgressEvent{
			Stage:   fmt.Sprintf("Completed with errors · %d/%d sent · %s", sent, total, err.Error()),
			Current: total,
			Total:   total,
			Percent: 100,
			Replied: sent,
			Done:    true,
			Err:     err,
		})
		return err
	}

	CommitCursorsForSlugs(st, cursorUpdates, dispatchedSlugs)
	doneStage := fmt.Sprintf("Sent %d/%d auto-reply message(s) (5s interval)", sent, total)
	emitDebug(progress, syncOpts, doneStage, "%s", doneStage)
	emitProgress(progress, ProgressEvent{
		Stage:   doneStage,
		Current: total,
		Total:   total,
		Percent: 100,
		Replied: sent,
		Done:    true,
	})
	return nil
}

func waitReplyDelay(ctx context.Context, delay time.Duration, index, total int, to string, uid uint32, progress chan<- ProgressEvent, opts SyncOptions) error {
	if delay <= 0 {
		return nil
	}
	if delay < time.Second {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
			return nil
		}
	}
	remaining := delay
	emitDebug(progress, opts, "", "Waiting %v before reply %d/%d to %q (UID %d) to avoid spam filters", delay, index+1, total, to, uid)
	for remaining > 0 {
		step := time.Second
		if remaining < step {
			step = remaining
		}
		secs := int((remaining + time.Second - 1) / time.Second)
		emitProgress(progress, ProgressEvent{
			Stage:   fmt.Sprintf("Waiting %ds before sending reply %d/%d to %s...", secs, index+1, total, to),
			Current: index,
			Total:   total,
			Percent: float64(index) / float64(total) * 100,
			LastUID: uid,
			Replied: index,
		})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(step):
		}
		remaining -= step
	}
	return nil
}

func fetchIMAPIncremental(cfg config.Config, lastUID, prevUIDValidity uint32) ([]Message, uint32, uint32, error) {
	return fetchIMAPIncrementalWithMailbox(context.Background(), cfg, lastUID, prevUIDValidity, cfg.Incoming.Mailbox, nil, SyncOptions{})
}

func fetchIMAPIncrementalWithMailbox(ctx context.Context, cfg config.Config, lastUID, prevUIDValidity uint32, mailbox string, progress chan<- ProgressEvent, opts SyncOptions) ([]Message, uint32, uint32, error) {
	addr := fmt.Sprintf("%s:%d", cfg.Incoming.Host, cfg.Incoming.Port)
	emitDebug(progress, opts, "", "IMAP dialing %s (TLS=%v)...", addr, cfg.Incoming.UseTLS)

	var client *imapclient.Client
	var err error
	if cfg.Incoming.UseTLS {
		client, err = imapclient.DialTLS(addr, &imapclient.Options{TLSConfig: &tls.Config{ServerName: cfg.Incoming.Host}})
	} else {
		client, err = imapclient.DialInsecure(addr, nil)
	}
	if err != nil {
		return nil, lastUID, prevUIDValidity, fmt.Errorf("imap dial %s: %w", addr, err)
	}
	defer client.Close()

	emitDebug(progress, opts, "", "IMAP logging in as %s...", cfg.Incoming.Username)
	if err := client.Login(cfg.Incoming.Username, cfg.Incoming.Password).Wait(); err != nil {
		return nil, lastUID, prevUIDValidity, fmt.Errorf("imap login %s: %w", cfg.Incoming.Username, err)
	}
	defer client.Logout()

	emitDebug(progress, opts, "", "IMAP selecting mailbox %q...", mailbox)
	selectData, err := client.Select(mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, lastUID, prevUIDValidity, &folderSelectError{Mailbox: mailbox, Err: err}
	}

	uidValidity := prevUIDValidity
	if selectData != nil {
		emitDebug(progress, opts, "", "IMAP selected %q: NumMessages=%d UIDNext=%d UIDValidity=%d (cursor lastUID=%d)", mailbox, selectData.NumMessages, selectData.UIDNext, selectData.UIDValidity, lastUID)
		if selectData.UIDValidity != 0 {
			if prevUIDValidity != 0 && selectData.UIDValidity != prevUIDValidity {
				lastUID = 0
			}
			uidValidity = selectData.UIDValidity
		}
		if selectData.NumMessages == 0 {
			return nil, lastUID, uidValidity, nil
		}
		if selectData.UIDNext > 0 && uint32(selectData.UIDNext) <= lastUID+1 {
			emitDebug(progress, opts, "", "IMAP %q up to date (UIDNext=%d <= lastUID+1=%d)", mailbox, selectData.UIDNext, lastUID+1)
			return nil, lastUID, uidValidity, nil
		}
	}

	var uidSet imap.UIDSet
	uidSet.AddRange(imap.UID(lastUID+1), 0)
	searchData, err := client.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{uidSet}}, nil).Wait()
	if err != nil {
		return nil, lastUID, uidValidity, fmt.Errorf("imap uid search %q: %w", mailbox, err)
	}

	rawUIDs := searchData.AllUIDs()
	var uids []imap.UID
	for _, u := range rawUIDs {
		if uint32(u) > lastUID {
			uids = append(uids, u)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	emitDebug(progress, opts, "", "IMAP UIDSearch %q returned %d total UID(s), %d > %d", mailbox, len(rawUIDs), len(uids), lastUID)
	if len(uids) == 0 {
		return nil, lastUID, uidValidity, nil
	}

	if !opts.FullResync && opts.MaxFetch > 0 && len(uids) > opts.MaxFetch {
		emitDebug(progress, opts, "", "Fetch New on %q capped to latest %d of %d message(s) (UID %d..%d)",
			mailbox, opts.MaxFetch, len(uids), uids[len(uids)-opts.MaxFetch], uids[len(uids)-1])
		uids = uids[len(uids)-opts.MaxFetch:]
	}

	const batchSize = 50
	var out []Message
	maxUID := lastUID
	bodySection := &imap.FetchItemBodySection{
		Specifier: imap.PartSpecifierText,
		Peek:      true,
	}

	for start := 0; start < len(uids); start += batchSize {
		if ctx.Err() != nil {
			return out, maxUID, uidValidity, ctx.Err()
		}
		end := start + batchSize
		if end > len(uids) {
			end = len(uids)
		}
		batch := uids[start:end]

		var fetchSet imap.UIDSet
		for _, u := range batch {
			fetchSet.AddNum(u)
		}

		stage := fmt.Sprintf("Fetching %s messages %d-%d of %d...", mailbox, start+1, end, len(uids))
		emitDebug(progress, opts, "", "IMAP fetching batch %d-%d of %d from %q", start+1, end, len(uids), mailbox)
		emitProgress(progress, ProgressEvent{
			Stage:       stage,
			Current:     end,
			Total:       len(uids),
			Percent:     float64(end) / float64(len(uids)) * 100,
			LastUID:     maxUID,
			UIDValidity: uidValidity,
		})

		fetchCmd := client.Fetch(fetchSet, &imap.FetchOptions{
			Envelope:    true,
			UID:         true,
			BodySection: []*imap.FetchItemBodySection{bodySection},
		})

		for {
			msg := fetchCmd.Next()
			if msg == nil {
				break
			}
			buf, collectErr := msg.Collect()
			if collectErr != nil {
				emitDebug(progress, opts, "", "WARNING failed collecting IMAP message in %q: %v", mailbox, collectErr)
				continue
			}
			uid := uint32(buf.UID)
			if uid <= lastUID {
				continue
			}
			if uid > maxUID {
				maxUID = uid
			}
			from := ""
			subject := ""
			msgID := ""
			if buf.Envelope != nil {
				subject = buf.Envelope.Subject
				msgID = buf.Envelope.MessageID
				if len(buf.Envelope.From) > 0 {
					from = buf.Envelope.From[0].Addr()
				}
			}
			bodyText := ""
			for _, sec := range buf.BodySection {
				bodyText = string(sec)
				break
			}
			if len(bodyText) > 65536 {
				bodyText = bodyText[:65536]
			}
			out = append(out, Message{
				UID:       uid,
				MessageID: msgID,
				From:      from,
				Subject:   subject,
				Body:      bodyText,
			})
		}
		if closeErr := fetchCmd.Close(); closeErr != nil {
			return out, maxUID, uidValidity, fmt.Errorf("imap fetch batch %q: %w", mailbox, closeErr)
		}
	}

	return out, maxUID, uidValidity, nil
}

func fetchPOP3Incremental(ctx context.Context, cfg config.Config, lastUID uint32, lastUIDL string, progress chan<- ProgressEvent, opts SyncOptions) ([]Message, uint32, error) {
	emitDebug(progress, opts, "", "POP3 dialing %s:%d (TLS=%v)...", cfg.Incoming.Host, cfg.Incoming.Port, cfg.Incoming.UseTLS)
	p := pop3.New(pop3.Opt{
		Host:       cfg.Incoming.Host,
		Port:       cfg.Incoming.Port,
		TLSEnabled: cfg.Incoming.UseTLS,
	})
	conn, err := p.NewConn()
	if err != nil {
		return nil, lastUID, fmt.Errorf("pop3 dial %s:%d: %w", cfg.Incoming.Host, cfg.Incoming.Port, err)
	}
	defer conn.Quit()

	emitDebug(progress, opts, "", "POP3 authenticating as %s...", cfg.Incoming.Username)
	if err := conn.Auth(cfg.Incoming.Username, cfg.Incoming.Password); err != nil {
		return nil, lastUID, fmt.Errorf("pop3 auth %s: %w", cfg.Incoming.Username, err)
	}
	msgs, err := conn.Uidl(0)
	if err != nil {
		return nil, lastUID, fmt.Errorf("pop3 uidl: %w", err)
	}
	emitDebug(progress, opts, "", "POP3 UIDL returned %d message(s) (lastUID=%d lastUIDL=%q)", len(msgs), lastUID, lastUIDL)

	startIdx := 0
	if lastUIDL != "" {
		for i, m := range msgs {
			if m.UID == lastUIDL {
				startIdx = i + 1
				break
			}
		}
	}
	if !opts.FullResync && opts.MaxFetch > 0 && len(msgs)-startIdx > opts.MaxFetch {
		newStart := len(msgs) - opts.MaxFetch
		emitDebug(progress, opts, "", "POP3 Fetch New capped to latest %d of %d message(s)", opts.MaxFetch, len(msgs)-startIdx)
		startIdx = newStart
	}

	var out []Message
	maxUID := lastUID
	for i := startIdx; i < len(msgs); i++ {
		if ctx.Err() != nil {
			return out, maxUID, ctx.Err()
		}
		m := msgs[i]
		if startIdx == 0 && uint32(m.ID) <= lastUID {
			continue
		}
		entity, err := conn.Retr(m.ID)
		if err != nil {
			emitDebug(progress, opts, "", "WARNING pop3 retr msg %d failed: %v", m.ID, err)
			continue
		}
		uid := uint32(m.ID)
		if uid > maxUID {
			maxUID = uid
		}

		var bodyBuf strings.Builder
		if mr := entity.MultipartReader(); mr != nil {
			for {
				part, partErr := mr.NextPart()
				if partErr != nil {
					break
				}
				ct := strings.ToLower(part.Header.Get("Content-Type"))
				if ct == "" || strings.HasPrefix(ct, "text/plain") {
					if data, readErr := io.ReadAll(io.LimitReader(part.Body, 32768)); readErr == nil {
						bodyBuf.Write(data)
						bodyBuf.WriteByte('\n')
					}
				} else {
					_, _ = io.Copy(io.Discard, io.LimitReader(part.Body, 4096))
				}
			}
		} else if entity.Body != nil {
			if data, readErr := io.ReadAll(io.LimitReader(entity.Body, 65536)); readErr == nil {
				bodyBuf.Write(data)
			}
		}

		out = append(out, Message{
			UID:       uid,
			MessageID: m.UID,
			From:      entity.Header.Get("From"),
			Subject:   entity.Header.Get("Subject"),
			Body:      bodyBuf.String(),
		})
	}
	return out, maxUID, nil
}

func extractEmailAddress(raw string) string {
	s := strings.TrimSpace(raw)
	if start := strings.LastIndex(s, "<"); start != -1 {
		if end := strings.Index(s[start+1:], ">"); end != -1 {
			s = s[start+1 : start+1+end]
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func isSelfOrAutomatedSender(cfg config.Config, rawFrom string) bool {
	addr := extractEmailAddress(rawFrom)
	if addr == "" {
		return true
	}
	for _, self := range []string{cfg.SMTP.FromEmail, cfg.SMTP.Username, cfg.Incoming.Username} {
		if s := extractEmailAddress(self); s != "" && addr == s {
			return true
		}
	}
	for _, prefix := range []string{"noreply", "no-reply", "do-not-reply", "donotreply", "mailer-daemon", "postmaster", "bounce"} {
		if strings.HasPrefix(addr, prefix) {
			return true
		}
	}
	return false
}

var headerSanitizer = strings.NewReplacer("\r", "", "\n", "")

func sendSMTPReply(cfg config.SMTPConfig, incoming Message, rule *marc.MARC) error {
	return SendEmail(cfg, incoming.From, rule.FormatReplySubject(incoming.Subject), incoming.MessageID, rule.AutoReplyMessage)
}

func SendEmail(cfg config.SMTPConfig, rawTo, rawSubject, rawInReplyTo, body string) error {
	if strings.TrimSpace(rawTo) == "" {
		return errors.New("recipient email address is empty")
	}
	if strings.TrimSpace(cfg.Host) == "" {
		return errors.New("SMTP host is not configured (set in Settings)")
	}
	if cfg.Port <= 0 {
		return fmt.Errorf("invalid SMTP port %d", cfg.Port)
	}
	fromEmail := strings.TrimSpace(cfg.FromEmail)
	if fromEmail == "" {
		fromEmail = strings.TrimSpace(cfg.Username)
	}
	if fromEmail == "" {
		return errors.New("SMTP From Email / Username is not configured")
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
	subject := headerSanitizer.Replace(rawSubject)
	to := headerSanitizer.Replace(rawTo)
	inReplyTo := headerSanitizer.Replace(rawInReplyTo)
	fromName := headerSanitizer.Replace(cfg.FromName)
	cleanFrom := headerSanitizer.Replace(fromEmail)

	var headers strings.Builder
	headers.WriteString(fmt.Sprintf("From: %s <%s>\r\n", fromName, cleanFrom))
	headers.WriteString(fmt.Sprintf("To: %s\r\n", to))
	headers.WriteString(fmt.Sprintf("Subject: %s\r\n", subject))
	if strings.TrimSpace(inReplyTo) != "" {
		headers.WriteString(fmt.Sprintf("In-Reply-To: %s\r\n", inReplyTo))
	}
	headers.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n")
	headers.WriteString(body)
	headers.WriteString("\r\n")
	rawMsg := headers.String()

	if cfg.UseTLS && cfg.Port == 465 {
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: cfg.Host})
		if err != nil {
			return err
		}
		client, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			_ = conn.Close()
			return err
		}
		defer client.Close()
		if err := client.Auth(auth); err != nil {
			return err
		}
		if err := client.Mail(cleanFrom); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		w, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := w.Write([]byte(rawMsg)); err != nil {
			_ = w.Close()
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		return client.Quit()
	}

	return smtp.SendMail(addr, auth, cleanFrom, []string{to}, []byte(rawMsg))
}
