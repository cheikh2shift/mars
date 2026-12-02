package mass

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/big"
	netmail "net/mail"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/mail"
	"github.com/mars-mail/mars/internal/store"
)

const (
	MinMassDelay = 1 * time.Minute
	MaxMassDelay = 2 * time.Minute
)

type CSVData struct {
	FilePath          string
	Headers           []string
	Rows              [][]string
	SuggestedEmailCol int
}

type MassItem struct {
	RowNumber int
	ToRaw     string
	Email     string
	Subject   string
	Body      string
}

type MassSendOptions struct {
	Debug     bool
	MinDelay  time.Duration
	MaxDelay  time.Duration
	DelayFunc func(minD, maxD time.Duration) time.Duration
	SendFunc  func(to, subject, body string) error
	LogFunc   func(string)
}

var placeholderRe = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)

func ParseCSVFile(path string) (*CSVData, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseCSVReader(path, f)
}

func ParseCSVReader(path string, r io.Reader) (*CSVData, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true

	records, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("parse csv: %w", err)
	}
	if len(records) < 2 {
		return nil, errors.New("csv must contain a header row and at least one data row")
	}

	rawHeaders := records[0]
	if len(rawHeaders) == 0 {
		return nil, errors.New("csv header row is empty")
	}
	rawHeaders[0] = strings.TrimPrefix(rawHeaders[0], "\ufeff")

	headers := make([]string, len(rawHeaders))
	nonEmptyHeaders := 0
	for i, h := range rawHeaders {
		headers[i] = strings.TrimSpace(h)
		if headers[i] == "" {
			headers[i] = fmt.Sprintf("column_%d", i+1)
		} else {
			nonEmptyHeaders++
		}
	}
	if nonEmptyHeaders == 0 {
		return nil, errors.New("csv header row contains no column names")
	}

	var rows [][]string
	for _, rec := range records[1:] {
		if isBlankRow(rec) {
			continue
		}
		row := make([]string, len(headers))
		for i := 0; i < len(headers) && i < len(rec); i++ {
			row[i] = strings.TrimSpace(rec[i])
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, errors.New("csv contains no non-empty data rows")
	}

	return &CSVData{
		FilePath:          path,
		Headers:           headers,
		Rows:              rows,
		SuggestedEmailCol: detectEmailColumn(headers),
	}, nil
}

func isBlankRow(rec []string) bool {
	for _, cell := range rec {
		if strings.TrimSpace(cell) != "" {
			return false
		}
	}
	return true
}

func detectEmailColumn(headers []string) int {
	for i, h := range headers {
		low := strings.ToLower(strings.TrimSpace(h))
		switch low {
		case "email", "e-mail", "email_address", "email address", "mail", "recipient", "to":
			return i
		}
	}
	for i, h := range headers {
		low := strings.ToLower(strings.TrimSpace(h))
		if strings.Contains(low, "email") || strings.Contains(low, "e-mail") {
			return i
		}
	}
	return -1
}

func parseValidEmail(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	addr, err := netmail.ParseAddress(trimmed)
	if err != nil || addr == nil {
		return "", false
	}
	email := strings.TrimSpace(addr.Address)
	parts := strings.Split(email, "@")
	if len(parts) != 2 || parts[0] == "" || !strings.Contains(parts[1], ".") {
		return "", false
	}
	return email, true
}

func CountValidEmails(data *CSVData, emailCol int) int {
	if data == nil || emailCol < 0 || emailCol >= len(data.Headers) {
		return 0
	}
	seen := make(map[string]struct{})
	for _, row := range data.Rows {
		if emailCol >= len(row) {
			continue
		}
		if addr, ok := parseValidEmail(row[emailCol]); ok {
			seen[strings.ToLower(addr)] = struct{}{}
		}
	}
	return len(seen)
}

func SampleRowMap(data *CSVData, cols []string) map[string]string {
	out := make(map[string]string)
	if data == nil || len(data.Rows) == 0 {
		return out
	}
	row := data.Rows[0]
	headerIdx := make(map[string]int, len(data.Headers))
	for i, h := range data.Headers {
		headerIdx[strings.ToLower(h)] = i
	}
	for _, col := range cols {
		if idx, ok := headerIdx[strings.ToLower(col)]; ok && idx < len(row) {
			out[col] = row[idx]
		}
	}
	return out
}

func RenderTemplate(tmpl string, headers []string, row []string, allowedCols []string) string {
	allowed := make(map[string]bool)
	if len(allowedCols) > 0 {
		for _, c := range allowedCols {
			allowed[strings.ToLower(strings.TrimSpace(c))] = true
		}
	}
	vals := make(map[string]string, len(headers))
	for i, h := range headers {
		key := strings.ToLower(strings.TrimSpace(h))
		if len(allowed) > 0 && !allowed[key] {
			continue
		}
		if i < len(row) {
			vals[key] = row[i]
		} else {
			vals[key] = ""
		}
	}
	return placeholderRe.ReplaceAllStringFunc(tmpl, func(match string) string {
		sub := placeholderRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		key := strings.ToLower(strings.TrimSpace(sub[1]))
		if v, ok := vals[key]; ok {
			return v
		}
		return match
	})
}

func BuildItems(data *CSVData, emailCol int, selectedCols []string, subjectTmpl, bodyTmpl string) ([]MassItem, int, error) {
	if data == nil {
		return nil, 0, errors.New("no CSV loaded")
	}
	if emailCol < 0 || emailCol >= len(data.Headers) {
		return nil, 0, errors.New("mandatory email column must be selected")
	}
	if strings.TrimSpace(subjectTmpl) == "" {
		return nil, 0, errors.New("subject template cannot be empty")
	}
	if strings.TrimSpace(bodyTmpl) == "" {
		return nil, 0, errors.New("message body template cannot be empty")
	}

	cols := make([]string, 0, len(selectedCols)+1)
	seenCol := make(map[string]bool)
	for _, c := range selectedCols {
		low := strings.ToLower(strings.TrimSpace(c))
		if low != "" && !seenCol[low] {
			seenCol[low] = true
			cols = append(cols, c)
		}
	}
	emailHeader := data.Headers[emailCol]
	if !seenCol[strings.ToLower(emailHeader)] {
		cols = append(cols, emailHeader)
	}

	var items []MassItem
	skippedInvalid := 0
	seenRecipients := make(map[string]struct{})

	for idx, row := range data.Rows {
		if emailCol >= len(row) {
			skippedInvalid++
			continue
		}
		rawEmail := row[emailCol]
		emailAddr, ok := parseValidEmail(rawEmail)
		if !ok {
			skippedInvalid++
			continue
		}
		lowerEmail := strings.ToLower(emailAddr)
		if _, dup := seenRecipients[lowerEmail]; dup {
			skippedInvalid++
			continue
		}
		seenRecipients[lowerEmail] = struct{}{}

		subj := strings.TrimSpace(RenderTemplate(subjectTmpl, data.Headers, row, cols))
		body := strings.TrimSpace(RenderTemplate(bodyTmpl, data.Headers, row, cols))
		if subj == "" {
			subj = strings.TrimSpace(subjectTmpl)
		}

		items = append(items, MassItem{
			RowNumber: idx + 1,
			ToRaw:     rawEmail,
			Email:     emailAddr,
			Subject:   subj,
			Body:      body,
		})
	}

	if len(items) == 0 {
		return nil, skippedInvalid, fmt.Errorf("no valid recipient email addresses found in column %q", emailHeader)
	}
	return items, skippedInvalid, nil
}

func RandomInterval(minD, maxD time.Duration) time.Duration {
	if minD <= 0 {
		minD = MinMassDelay
	}
	if maxD < minD {
		maxD = minD
	}
	spanMs := (maxD - minD).Milliseconds()
	if spanMs <= 0 {
		return minD
	}
	n, err := rand.Int(rand.Reader, big.NewInt(spanMs+1))
	if err != nil {
		return minD + time.Duration(spanMs/2)*time.Millisecond
	}
	return minD + time.Duration(n.Int64())*time.Millisecond
}

func SendCampaign(ctx context.Context, smtpCfg config.SMTPConfig, st *store.Store, csvPath string, items []MassItem, progress chan<- mail.ProgressEvent, opts MassSendOptions) error {
	minD := opts.MinDelay
	if minD <= 0 {
		minD = MinMassDelay
	}
	maxD := opts.MaxDelay
	if maxD < minD {
		maxD = MaxMassDelay
		if maxD < minD {
			maxD = minD
		}
	}
	chooseDelay := opts.DelayFunc
	if chooseDelay == nil {
		chooseDelay = RandomInterval
	}
	sendFn := opts.SendFunc
	if sendFn == nil {
		sendFn = func(to, subject, body string) error {
			return mail.SendEmail(smtpCfg, to, subject, "", body)
		}
	}

	total := len(items)
	if total == 0 {
		emitMassProgress(progress, mail.ProgressEvent{Stage: "No mass emails selected to send", Percent: 100, Done: true})
		return nil
	}

	sent := 0
	var sendErrs []string

	for i, item := range items {
		if ctx.Err() != nil {
			err := ctx.Err()
			emitMassProgress(progress, mail.ProgressEvent{
				Stage:   fmt.Sprintf("Campaign cancelled after %d/%d email(s)", sent, total),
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
			delay := chooseDelay(minD, maxD)
			if err := waitMassDelay(ctx, delay, i, total, item.Email, progress, opts); err != nil {
				emitMassProgress(progress, mail.ProgressEvent{
					Stage:   fmt.Sprintf("Campaign cancelled after %d/%d email(s)", sent, total),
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

		stage := fmt.Sprintf("Sending email %d/%d to %s...", i+1, total, item.Email)
		logMass(progress, opts, stage, "Sending mass email %d/%d to %q (subject=%q)", i+1, total, item.Email, item.Subject)
		emitMassProgress(progress, mail.ProgressEvent{
			Stage:   stage,
			Current: i,
			Total:   total,
			Percent: float64(i) / float64(total) * 100,
			Replied: sent,
		})

		if err := sendFn(item.Email, item.Subject, item.Body); err != nil {
			errMsg := fmt.Sprintf("Send failed for %s: %v", item.Email, err)
			logMass(progress, opts, errMsg, "ERROR %s", errMsg)
			sendErrs = append(sendErrs, errMsg)
			continue
		}

		if st != nil {
			_ = st.LogMassEmail(csvPath, item.Email, item.Subject)
		}
		sent++
		okStage := fmt.Sprintf("Sent %d/%d to %s", sent, total, item.Email)
		logMass(progress, opts, okStage, "Sent mass email %d/%d cleanly to %q", sent, total, item.Email)
		emitMassProgress(progress, mail.ProgressEvent{
			Stage:   okStage,
			Current: i + 1,
			Total:   total,
			Percent: float64(i+1) / float64(total) * 100,
			Replied: sent,
		})
	}

	if len(sendErrs) > 0 {
		err := fmt.Errorf("%d email send error(s); first: %s", len(sendErrs), sendErrs[0])
		emitMassProgress(progress, mail.ProgressEvent{
			Stage:   fmt.Sprintf("Campaign finished with errors · %d/%d sent · %s", sent, total, err.Error()),
			Current: total,
			Total:   total,
			Percent: 100,
			Replied: sent,
			Done:    true,
			Err:     err,
		})
		return err
	}

	doneStage := fmt.Sprintf("Mass campaign complete · Sent %d/%d email(s) (1–2m random interval)", sent, total)
	logMass(progress, opts, doneStage, "%s", doneStage)
	emitMassProgress(progress, mail.ProgressEvent{
		Stage:   doneStage,
		Current: total,
		Total:   total,
		Percent: 100,
		Replied: sent,
		Done:    true,
	})
	return nil
}

func waitMassDelay(ctx context.Context, delay time.Duration, index, total int, to string, progress chan<- mail.ProgressEvent, opts MassSendOptions) error {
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
	logMass(progress, opts, "", "Waiting %s before email %d/%d to %q (random 1-2m anti-spam interval)", formatShortDuration(delay), index+1, total, to)
	remaining := delay
	for remaining > 0 {
		step := time.Second
		if remaining < step {
			step = remaining
		}
		secs := int((remaining + time.Second - 1) / time.Second)
		emitMassProgress(progress, mail.ProgressEvent{
			Stage:   fmt.Sprintf("Waiting %s before sending email %d/%d to %s...", formatSeconds(secs), index+1, total, to),
			Current: index,
			Total:   total,
			Percent: float64(index) / float64(total) * 100,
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

func formatShortDuration(d time.Duration) string {
	secs := int(d.Round(time.Second).Seconds())
	return formatSeconds(secs)
}

func formatSeconds(secs int) string {
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	rem := secs % 60
	return fmt.Sprintf("%dm%02ds", mins, rem)
}

func emitMassProgress(ch chan<- mail.ProgressEvent, ev mail.ProgressEvent) {
	if ch != nil {
		ch <- ev
	}
}

func logMass(ch chan<- mail.ProgressEvent, opts MassSendOptions, stage, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg)
	if opts.LogFunc != nil {
		opts.LogFunc(line)
	}
	if opts.Debug {
		emitMassProgress(ch, mail.ProgressEvent{
			Stage:   stage,
			LogLine: line,
		})
	} else if stage != "" {
		emitMassProgress(ch, mail.ProgressEvent{
			Stage: stage,
		})
	}
}
