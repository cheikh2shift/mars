package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/progress"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/mars-mail/mars/internal/auth"
	"github.com/mars-mail/mars/internal/config"
	"github.com/mars-mail/mars/internal/mail"
	"github.com/mars-mail/mars/internal/marc"
	"github.com/mars-mail/mars/internal/mass"
	"github.com/mars-mail/mars/internal/openrouter"
	"github.com/mars-mail/mars/internal/store"
)

type screen int

const (
	screenAuth screen = iota
	screenModelPicker
	screenDashboard
	screenReviewReplies
	screenGenerateMARC
	screenEditMARC
	screenInspectMARC
	screenSettings
	screenMassPickCSV
	screenMassColumns
	screenMassPrompt
	screenMassEditTemplate
	screenMassReview
)

var (
	marsRed     = lipgloss.Color("#DC3C28")
	mutedText   = lipgloss.Color("#8B93A7")
	greenText   = lipgloss.Color("#34D399")
	amberText   = lipgloss.Color("#FBBF24")
	panelBorder = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("#2A3040")).Padding(1, 2)
	titleStyle  = lipgloss.NewStyle().Bold(true).Foreground(marsRed)
	statusBar   = lipgloss.NewStyle().Background(lipgloss.Color("#141821")).Foreground(lipgloss.Color("#EDF0F7")).Padding(0, 1)
)

type model struct {
	cfg            config.Config
	store          *store.Store
	activeScreen   screen
	authInput      textinput.Model
	oauthURL       string
	modelSearch    textinput.Model
	strategyInput  textarea.Model
	keywordsInput  textinput.Model
	subjectInput   textinput.Model
	replyEditInput textarea.Model
	editMatchMode  string
	editFocus      int
	editingMARC    *marc.MARC
	models         []openrouter.Model
	filtered       []openrouter.Model
	selectedIdx    int
	marcs          []store.MARCRecord
	marcCursor     int
	inspectedYAML  string
	pendingMARC    *openrouter.GeneratedMARC
	generatingMARC bool
	genErr         string
	statusMsg      string
	debugMode      bool
	syncing        bool
	syncErr        string
	syncLogs       []string
	syncCh         chan mail.ProgressEvent
	progressBar    progress.Model
	lastEvent      mail.ProgressEvent
	lastUID        uint32
	totalReplies   int
	totalMassSent  int
	width          int

	scanResult       *mail.ScanResult
	reviewRules      []string
	reviewMARCFilter int
	reviewPage       int
	reviewCursor     int
	reviewSelected   map[string]bool
	sendingReplies   bool
	sendDone         bool
	sendErr          string
	sendBatch        []mail.PendingReply
	sendCancel       context.CancelFunc

	massDir           string
	massEntries       []massFileEntry
	massFileCursor    int
	massFileScroll    int
	massShowAll       bool
	massErr           string
	massCSV           *mass.CSVData
	massEmailCol      int
	massColSelected   map[int]bool
	massColCursor     int
	massColScroll     int
	massPromptInput   textarea.Model
	massGenerating    bool
	massSubjectInput  textinput.Model
	massBodyInput     textarea.Model
	massTmplFocus     int
	massItems         []mass.MassItem
	massSkippedCount  int
	massSelected      map[int]bool
	massReviewPage    int
	massReviewCursor  int
	massPreviewOpen   bool
	massSending       bool
	massSendDone      bool
	massSendErr       string
	massSendBatch     []mass.MassItem
	massSendCancel    context.CancelFunc
	massLogs          []string

	settingsInputs []textinput.Model
	settingsFocus  int
}

type massFileEntry struct {
	name  string
	path  string
	isDir bool
	size  int64
}

type syncTickMsg struct {
	ev   mail.ProgressEvent
	open bool
}
type sendTickMsg struct {
	ev   mail.ProgressEvent
	open bool
}
type massTickMsg struct {
	ev   mail.ProgressEvent
	open bool
}
type modelsLoadedMsg struct{ models []openrouter.Model }
type oauthStartedMsg struct {
	sess *auth.PKCESession
	err  error
}
type oauthCompleteMsg struct {
	apiKey string
	err    error
}
type marcGeneratedMsg struct {
	proposed *openrouter.GeneratedMARC
	err      error
}
type massGeneratedMsg struct {
	tmpl *openrouter.GeneratedMassTemplate
	err  error
}

func buildSettingsInputs(cfg config.Config) []textinput.Model {
	fields := []struct {
		placeholder string
		value       string
		password    bool
	}{
		{"OpenRouter API Key", cfg.OpenRouterAPIKey, true},
		{"Incoming Host (imap.gmail.com)", cfg.Incoming.Host, false},
		{"Incoming Port (993 / 995)", strconv.Itoa(cfg.Incoming.Port), false},
		{"Incoming Username", cfg.Incoming.Username, false},
		{"Incoming Password", cfg.Incoming.Password, true},
		{"Incoming Mailbox (INBOX)", cfg.Incoming.Mailbox, false},
		{"SMTP Host (smtp.gmail.com)", cfg.SMTP.Host, false},
		{"SMTP Port (587)", strconv.Itoa(cfg.SMTP.Port), false},
		{"SMTP From Name", cfg.SMTP.FromName, false},
		{"SMTP From Email", cfg.SMTP.FromEmail, false},
		{"SMTP Username", cfg.SMTP.Username, false},
		{"SMTP Password", cfg.SMTP.Password, true},
		{"Max Retries (e.g. 4)", strconv.Itoa(cfg.Retry.MaxRetries), false},
		{"Initial Backoff ms (e.g. 1000)", strconv.Itoa(cfg.Retry.InitialBackoffMs), false},
		{"Max Backoff ms (e.g. 30000)", strconv.Itoa(cfg.Retry.MaxBackoffMs), false},
	}

	inputs := make([]textinput.Model, len(fields))
	for i, f := range fields {
		ti := textinput.New()
		ti.Placeholder = f.placeholder
		ti.SetValue(f.value)
		if f.password {
			ti.EchoMode = textinput.EchoPassword
		}
		if i == 0 {
			ti.Focus()
		}
		inputs[i] = ti
	}
	return inputs
}

func NewModel(cfg config.Config, st *store.Store, debug bool) model {
	authIn := textinput.New()
	authIn.Placeholder = "sk-or-v1-... (or press 'o' for OpenRouter OAuth2)"
	authIn.EchoMode = textinput.EchoPassword
	authIn.Focus()

	searchIn := textinput.New()
	searchIn.Placeholder = "Search OpenRouter models (e.g. claude, gpt-4o, gemini, llama)..."

	stratIn := textarea.New()
	stratIn.Placeholder = "Describe your auto-reply strategy in plain English (multi-line text wrapping enabled)..."
	stratIn.CharLimit = 0
	stratIn.ShowLineNumbers = false
	stratIn.SetWidth(76)
	stratIn.SetHeight(6)
	stratIn.Focus()

	kwIn := textinput.New()
	kwIn.Placeholder = "Comma-separated keywords (e.g. invoice, billing, receipt)"
	kwIn.Width = 72

	subjIn := textinput.New()
	subjIn.Placeholder = `Reply subject prefix (default: "RE: ")`
	subjIn.Width = 72

	replyIn := textarea.New()
	replyIn.Placeholder = "Edit the generated auto-reply message (multi-line text wrapping enabled)..."
	replyIn.CharLimit = 0
	replyIn.ShowLineNumbers = false
	replyIn.SetWidth(76)
	replyIn.SetHeight(8)

	massPromptIn := textarea.New()
	massPromptIn.Placeholder = "Describe the email to send (e.g., 'Write a friendly follow-up to {{first_name}} at {{company}} inviting them to book a demo')..."
	massPromptIn.CharLimit = 0
	massPromptIn.ShowLineNumbers = false
	massPromptIn.SetWidth(76)
	massPromptIn.SetHeight(6)

	massSubjIn := textinput.New()
	massSubjIn.Placeholder = "Email subject template (supports {{column}} placeholders)"
	massSubjIn.Width = 72

	massBodyIn := textarea.New()
	massBodyIn.Placeholder = "Edit the templated email body (use {{column}} placeholders from your selected CSV columns)..."
	massBodyIn.CharLimit = 0
	massBodyIn.ShowLineNumbers = false
	massBodyIn.SetWidth(76)
	massBodyIn.SetHeight(9)

	startScreen := screenAuth
	if cfg.OpenRouterAPIKey != "" && cfg.SelectedModel != "" {
		startScreen = screenDashboard
	} else if cfg.OpenRouterAPIKey != "" {
		startScreen = screenModelPicker
	}

	marcs, _ := st.ListMARCs()
	slug := "default"
	if len(marcs) > 0 {
		slug = marcs[0].Slug
	}
	cur, _ := st.GetCursor(slug, string(cfg.Incoming.Protocol), cfg.Incoming.Host, cfg.Incoming.Mailbox)
	replies, _ := st.CountReplies()
	massCount, _ := st.CountMassEmails()

	return model{
		cfg:              cfg,
		store:            st,
		activeScreen:     startScreen,
		authInput:        authIn,
		modelSearch:      searchIn,
		strategyInput:    stratIn,
		keywordsInput:    kwIn,
		subjectInput:     subjIn,
		replyEditInput:   replyIn,
		editMatchMode:    "all",
		marcs:            marcs,
		progressBar:      progress.New(progress.WithSolidFill("#DC3C28")),
		statusMsg:        "Ready",
		debugMode:        debug,
		lastUID:          cur.LastUID,
		totalReplies:     replies,
		totalMassSent:    massCount,
		width:            96,
		massEmailCol:     -1,
		massPromptInput:  massPromptIn,
		massSubjectInput: massSubjIn,
		massBodyInput:    massBodyIn,
		settingsInputs:   buildSettingsInputs(cfg),
	}
}

func (m model) Init() tea.Cmd {
	if m.activeScreen == screenModelPicker {
		return tea.Batch(textinput.Blink, tea.EnableBracketedPaste, loadModelsCmd(m.cfg.OpenRouterAPIKey))
	}
	return tea.Batch(textinput.Blink, tea.EnableBracketedPaste)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.progressBar.Width = max(20, msg.Width-48)
		m.strategyInput.SetWidth(max(40, msg.Width-12))
		m.keywordsInput.Width = max(36, msg.Width-14)
		m.subjectInput.Width = max(36, msg.Width-14)
		m.replyEditInput.SetWidth(max(40, msg.Width-12))
		m.massPromptInput.SetWidth(max(40, msg.Width-12))
		m.massSubjectInput.Width = max(36, msg.Width-14)
		m.massBodyInput.SetWidth(max(40, msg.Width-12))

	case modelsLoadedMsg:
		m.models = msg.models
		m.filtered = msg.models
		m.selectedIdx = 0
		return m, nil

	case oauthStartedMsg:
		if msg.err != nil {
			m.statusMsg = "OAuth2 failed to start: " + msg.err.Error()
			return m, nil
		}
		m.oauthURL = msg.sess.AuthURL
		m.statusMsg = "Waiting for OpenRouter OAuth2 browser callback..."
		openBrowserSilent(msg.sess.AuthURL)
		return m, waitForOAuthCmd(msg.sess)

	case oauthCompleteMsg:
		m.oauthURL = ""
		if msg.err != nil {
			m.statusMsg = "OAuth2 failed: " + msg.err.Error()
			return m, nil
		}
		m.cfg.OpenRouterAPIKey = msg.apiKey
		m.cfg.AuthMethod = "oauth2"
		_ = config.Save(m.cfg)
		m.settingsInputs = buildSettingsInputs(m.cfg)
		m.activeScreen = screenModelPicker
		m.modelSearch.Focus()
		m.statusMsg = "OpenRouter OAuth2 connected"
		return m, loadModelsCmd(m.cfg.OpenRouterAPIKey)

	case marcGeneratedMsg:
		m.generatingMARC = false
		if msg.err != nil {
			m.genErr = msg.err.Error()
			m.statusMsg = "MARC generation failed: " + msg.err.Error()
			return m, nil
		}
		m.genErr = ""
		m.pendingMARC = msg.proposed
		m.strategyInput.Blur()
		m.keywordsInput.Width = max(36, m.width-14)
		m.keywordsInput.SetValue(strings.Join(msg.proposed.Keywords, ", "))
		m.subjectInput.Width = max(36, m.width-14)
		subj := msg.proposed.ReplySubjectPrefix
		if strings.TrimSpace(subj) == "" {
			subj = "RE: "
		}
		m.subjectInput.SetValue(subj)
		m.editMatchMode = "all"
		if strings.EqualFold(strings.TrimSpace(msg.proposed.MatchMode), "any") {
			m.editMatchMode = "any"
		}
		m.replyEditInput.SetWidth(max(40, m.width-12))
		m.replyEditInput.SetValue(msg.proposed.AutoReplyMessage)
		m.statusMsg = "Edit keywords/subject/message ([Tab] switch, [Ctrl+T] match mode), [Ctrl+S] Save, [Esc] Reject"
		return m, m.setEditFocus(0)

	case syncTickMsg:
		if !msg.open {
			m.syncing = false
			m.syncCh = nil
			m.totalReplies, _ = m.store.CountReplies()
			return m, nil
		}
		m.lastEvent = msg.ev
		if msg.ev.LastUID > 0 {
			m.lastUID = msg.ev.LastUID
		}
		if msg.ev.LogLine != "" {
			m.syncLogs = append(m.syncLogs, msg.ev.LogLine)
			if len(m.syncLogs) > 200 {
				m.syncLogs = m.syncLogs[len(m.syncLogs)-200:]
			}
		}
		if msg.ev.Err != nil {
			m.syncErr = msg.ev.Err.Error()
		}
		if msg.ev.Stage != "" {
			m.statusMsg = msg.ev.Stage
		}
		if msg.ev.Done {
			m.syncing = false
			m.syncCh = nil
			m.totalReplies, _ = m.store.CountReplies()
			if msg.ev.Err == nil && msg.ev.ScanResult != nil && len(msg.ev.ScanResult.PendingReplies) > 0 {
				m.scanResult = msg.ev.ScanResult
				m.rebuildReviewRules()
				m.reviewSelected = make(map[string]bool, len(m.scanResult.PendingReplies))
				for _, it := range m.scanResult.PendingReplies {
					m.reviewSelected[replyKey(it)] = true
				}
				m.reviewPage = 0
				m.reviewCursor = 0
				m.reviewMARCFilter = 0
				m.sendingReplies = false
				m.sendDone = false
				m.sendErr = ""
				m.activeScreen = screenReviewReplies
				m.statusMsg = fmt.Sprintf("Scan complete: %d match(es). Use [↑/↓] & [Space] to select, [Enter] to send (5s delay).", len(m.scanResult.PendingReplies))
			}
			return m, nil
		}
		return m, waitForSyncProgress(m.syncCh)

	case sendTickMsg:
		if !msg.open {
			m.sendingReplies = false
			m.sendDone = true
			m.syncCh = nil
			if m.sendCancel != nil {
				m.sendCancel()
				m.sendCancel = nil
			}
			m.totalReplies, _ = m.store.CountReplies()
			return m, nil
		}
		m.lastEvent = msg.ev
		if msg.ev.LastUID > 0 {
			m.lastUID = msg.ev.LastUID
		}
		if msg.ev.LogLine != "" {
			m.syncLogs = append(m.syncLogs, msg.ev.LogLine)
			if len(m.syncLogs) > 200 {
				m.syncLogs = m.syncLogs[len(m.syncLogs)-200:]
			}
		}
		if msg.ev.Err != nil {
			m.sendErr = msg.ev.Err.Error()
		}
		if msg.ev.Stage != "" {
			m.statusMsg = msg.ev.Stage
		}
		m.totalReplies, _ = m.store.CountReplies()
		if msg.ev.Done {
			m.sendingReplies = false
			m.sendDone = true
			m.syncCh = nil
			if m.sendCancel != nil {
				m.sendCancel()
				m.sendCancel = nil
			}
			if msg.ev.Err == nil {
				m.removeSentBatchFromScan()
			}
			return m, nil
		}
		return m, waitForSendProgress(m.syncCh)

	case massGeneratedMsg:
		m.massGenerating = false
		if msg.err != nil {
			m.massErr = msg.err.Error()
			m.statusMsg = "Mass template generation failed: " + msg.err.Error()
			return m, nil
		}
		m.massErr = ""
		m.massPromptInput.Blur()
		m.massSubjectInput.Width = max(36, m.width-14)
		m.massSubjectInput.SetValue(msg.tmpl.SubjectTemplate)
		m.massBodyInput.SetWidth(max(40, m.width-12))
		m.massBodyInput.SetValue(msg.tmpl.BodyTemplate)
		m.activeScreen = screenMassEditTemplate
		m.statusMsg = "Review & edit generated subject/body ([Tab] switch field, [Ctrl+S] build recipients)"
		return m, m.setMassTemplateFocus(0)

	case massTickMsg:
		if !msg.open {
			m.massSending = false
			m.massSendDone = true
			m.syncCh = nil
			if m.massSendCancel != nil {
				m.massSendCancel()
				m.massSendCancel = nil
			}
			m.totalMassSent, _ = m.store.CountMassEmails()
			return m, nil
		}
		m.lastEvent = msg.ev
		if msg.ev.LogLine != "" {
			m.appendMassLog(msg.ev.LogLine)
		} else if !m.debugMode && msg.ev.Stage != "" && !strings.HasPrefix(msg.ev.Stage, "Waiting ") {
			m.appendMassLog(fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), msg.ev.Stage))
		}
		if msg.ev.Err != nil {
			m.massSendErr = msg.ev.Err.Error()
		}
		if msg.ev.Stage != "" {
			m.statusMsg = msg.ev.Stage
		}
		m.totalMassSent, _ = m.store.CountMassEmails()
		if msg.ev.Done {
			m.massSending = false
			m.massSendDone = true
			m.syncCh = nil
			if m.massSendCancel != nil {
				m.massSendCancel()
				m.massSendCancel = nil
			}
			return m, nil
		}
		return m, waitForMassProgress(m.syncCh)

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}

		switch m.activeScreen {
		case screenAuth:
			switch msg.String() {
			case "o":
				if m.oauthURL == "" {
					m.statusMsg = "Starting OpenRouter OAuth2 PKCE..."
					return m, startOAuthSessionCmd()
				}
			case "enter":
				if key := strings.TrimSpace(m.authInput.Value()); key != "" {
					m.cfg.OpenRouterAPIKey = key
					m.cfg.AuthMethod = "api_key"
					_ = config.Save(m.cfg)
					m.settingsInputs = buildSettingsInputs(m.cfg)
					m.activeScreen = screenModelPicker
					m.modelSearch.Focus()
					return m, loadModelsCmd(m.cfg.OpenRouterAPIKey)
				}
			}
			var cmd tea.Cmd
			m.authInput, cmd = m.authInput.Update(msg)
			return m, cmd

		case screenModelPicker:
			switch msg.String() {
			case "up":
				if m.selectedIdx > 0 {
					m.selectedIdx--
				}
				return m, nil
			case "down":
				if m.selectedIdx < len(m.filtered)-1 {
					m.selectedIdx++
				}
				return m, nil
			case "enter":
				if len(m.filtered) > 0 {
					m.cfg.SelectedModel = m.filtered[m.selectedIdx].ID
					_ = config.Save(m.cfg)
					m.activeScreen = screenDashboard
					m.statusMsg = "Selected model: " + m.cfg.SelectedModel
				}
				return m, nil
			}
			var cmd tea.Cmd
			m.modelSearch, cmd = m.modelSearch.Update(msg)
			m.filterModels()
			return m, cmd

		case screenDashboard:
			switch msg.String() {
			case "up":
				if m.marcCursor > 0 {
					m.marcCursor--
				}
			case "down":
				if m.marcCursor < len(m.marcs)-1 {
					m.marcCursor++
				}
			case " ":
				if len(m.marcs) > 0 {
					rec := m.marcs[m.marcCursor]
					if loaded, err := marc.ReadFile(rec.FilePath); err == nil {
						loaded.Enabled = !loaded.Enabled
						if path, err := marc.WriteFile(loaded); err == nil {
							_ = m.store.UpsertMARC(loaded, path)
							m.marcs, _ = m.store.ListMARCs()
							m.statusMsg = fmt.Sprintf("Toggled %s (enabled=%v)", loaded.Slug, loaded.Enabled)
						}
					}
				}
			case "v":
				if len(m.marcs) > 0 {
					if raw, err := os.ReadFile(m.marcs[m.marcCursor].FilePath); err == nil {
						m.inspectedYAML = string(raw)
						m.activeScreen = screenInspectMARC
					}
				}
			case "e":
				if len(m.marcs) > 0 {
					rec := m.marcs[m.marcCursor]
					if loaded, err := marc.ReadFile(rec.FilePath); err == nil {
						m.editingMARC = loaded
						m.keywordsInput.Width = max(36, m.width-14)
						m.keywordsInput.SetValue(strings.Join(loaded.Keywords, ", "))
						m.subjectInput.Width = max(36, m.width-14)
						m.subjectInput.SetValue(loaded.EffectiveReplySubjectPrefix())
						m.editMatchMode = loaded.EffectiveMatchMode()
						m.replyEditInput.SetWidth(max(40, m.width-12))
						m.replyEditInput.SetValue(loaded.AutoReplyMessage)
						m.activeScreen = screenEditMARC
						m.statusMsg = "Editing " + loaded.Slug + ".marc ([Tab] switch field, [Ctrl+T] toggle all/any, [Ctrl+S] save)"
						return m, m.setEditFocus(0)
					}
				}
			case "d":
				if len(m.marcs) > 0 {
					rec := m.marcs[m.marcCursor]
					_ = os.Remove(rec.FilePath)
					_ = m.store.DeleteMARC(rec.Slug)
					m.marcs, _ = m.store.ListMARCs()
					if m.marcCursor >= len(m.marcs) && m.marcCursor > 0 {
						m.marcCursor--
					}
					m.statusMsg = "Deleted " + rec.Slug + ".marc"
				}
			case "n":
				m.activeScreen = screenGenerateMARC
				m.pendingMARC = nil
				m.generatingMARC = false
				m.genErr = ""
				m.keywordsInput.Blur()
				m.keywordsInput.SetValue("")
				m.subjectInput.Blur()
				m.subjectInput.SetValue("")
				m.replyEditInput.Blur()
				m.replyEditInput.SetValue("")
				m.strategyInput.SetValue("")
				return m, m.strategyInput.Focus()
			case "s":
				m.settingsInputs = buildSettingsInputs(m.cfg)
				m.settingsFocus = 0
				m.activeScreen = screenSettings
			case "m":
				m.activeScreen = screenModelPicker
				m.modelSearch.Focus()
				return m, loadModelsCmd(m.cfg.OpenRouterAPIKey)
			case "f":
				if !m.syncing {
					return m, m.startSync(false)
				}
			case "F":
				if !m.syncing {
					return m, m.startSync(true)
				}
			case "b":
				m.openMassCSVWorkflow()
				return m, nil
			case "q":
				return m, tea.Quit
			}

		case screenReviewReplies:
			if m.sendingReplies {
				if msg.String() == "esc" {
					if m.sendCancel != nil {
						m.sendCancel()
					}
					m.statusMsg = "Cancelling queued reply dispatch..."
				}
				return m, nil
			}
			if m.sendDone {
				switch msg.String() {
				case "enter", "esc", "q":
					m.sendDone = false
					m.sendErr = ""
					if m.scanResult != nil && len(m.scanResult.PendingReplies) > 0 {
						m.reviewPage = 0
						m.reviewCursor = 0
						m.statusMsg = fmt.Sprintf("%d remaining message(s) — [Space] to select, [Enter] to send, [Esc] to finish", len(m.scanResult.PendingReplies))
						return m, nil
					}
					m.scanResult = nil
					m.reviewSelected = nil
					m.activeScreen = screenDashboard
					return m, nil
				}
				return m, nil
			}
			const perPage = 5
			items := m.filteredReviewReplies()
			totalPages := max(1, (len(items)+perPage-1)/perPage)
			if m.reviewCursor >= len(items) && len(items) > 0 {
				m.reviewCursor = len(items) - 1
			}
			switch msg.String() {
			case "up", "k":
				if m.reviewCursor > 0 {
					m.reviewCursor--
					m.reviewPage = m.reviewCursor / perPage
				}
			case "down", "j":
				if m.reviewCursor < len(items)-1 {
					m.reviewCursor++
					m.reviewPage = m.reviewCursor / perPage
				}
			case "left", "p", "pgup":
				if m.reviewPage > 0 {
					m.reviewPage--
					m.reviewCursor = m.reviewPage * perPage
				}
			case "right", "n", "pgdown":
				if m.reviewPage < totalPages-1 {
					m.reviewPage++
					m.reviewCursor = m.reviewPage * perPage
				}
			case " ":
				if len(items) > 0 && m.reviewCursor >= 0 && m.reviewCursor < len(items) {
					if m.reviewSelected == nil {
						m.reviewSelected = make(map[string]bool)
					}
					k := replyKey(items[m.reviewCursor])
					m.reviewSelected[k] = !m.reviewSelected[k]
					m.statusMsg = fmt.Sprintf("%d of %d message(s) selected to send", len(m.selectedReviewReplies()), len(items))
				}
			case "a":
				if len(items) > 0 {
					if m.reviewSelected == nil {
						m.reviewSelected = make(map[string]bool)
					}
					allSelected := len(m.selectedReviewReplies()) == len(items)
					for _, it := range items {
						m.reviewSelected[replyKey(it)] = !allSelected
					}
					m.statusMsg = fmt.Sprintf("%d of %d message(s) selected to send", len(m.selectedReviewReplies()), len(items))
				}
			case "tab":
				if len(m.reviewRules) > 1 {
					m.reviewMARCFilter = (m.reviewMARCFilter + 1) % (len(m.reviewRules) + 1)
					m.reviewPage = 0
					m.reviewCursor = 0
				}
			case "enter":
				selected := m.selectedReviewReplies()
				if len(selected) == 0 {
					m.statusMsg = "No messages selected — press [Space] to select messages or [a] to toggle all"
					return m, nil
				}
				return m, m.startSendReplies(selected)
			case "esc", "q":
				m.scanResult = nil
				m.reviewRules = nil
				m.reviewSelected = nil
				m.activeScreen = screenDashboard
				m.statusMsg = "Returned to dashboard (unselected messages were not sent)"
			}
			return m, nil

		case screenInspectMARC:
			if msg.String() == "esc" || msg.String() == "q" || msg.String() == "enter" {
				m.activeScreen = screenDashboard
			}

		case screenGenerateMARC:
			if m.pendingMARC != nil {
				switch msg.String() {
				case "tab":
					return m, m.setEditFocus(m.editFocus + 1)
				case "shift+tab":
					return m, m.setEditFocus(m.editFocus - 1)
				case "ctrl+t":
					if m.editMatchMode == "all" {
						m.editMatchMode = "any"
					} else {
						m.editMatchMode = "all"
					}
					m.statusMsg = "Match mode set to " + strings.ToUpper(m.editMatchMode)
					return m, nil
				case "ctrl+s":
					kws := parseKeywordsCSV(m.keywordsInput.Value())
					if len(kws) == 0 {
						m.statusMsg = "At least one keyword is required"
						return m, nil
					}
					subjectPrefix := m.subjectInput.Value()
					if strings.TrimSpace(subjectPrefix) == "" {
						subjectPrefix = "RE: "
					}
					editedMsg := strings.TrimSpace(m.replyEditInput.Value())
					if editedMsg == "" {
						m.statusMsg = "Auto-reply message cannot be empty"
						return m, nil
					}
					newM := &marc.MARC{
						Name:               m.pendingMARC.Name,
						Slug:               marc.Slugify(m.pendingMARC.Name),
						Enabled:            true,
						MatchMode:          m.editMatchMode,
						Keywords:           kws,
						ExcludeKeywords:    m.pendingMARC.ExcludeKeywords,
						ReplySubjectPrefix: subjectPrefix,
						AutoReplyMessage:   editedMsg,
						CooldownHours:      m.pendingMARC.CooldownHours,
					}
					path, err := marc.WriteFile(newM)
					if err != nil {
						m.statusMsg = "Failed to save MARC: " + err.Error()
						return m, nil
					}
					_ = m.store.UpsertMARC(newM, path)
					m.marcs, _ = m.store.ListMARCs()
					m.statusMsg = "Saved " + path
					m.pendingMARC = nil
					m.keywordsInput.Blur()
					m.subjectInput.Blur()
					m.replyEditInput.Blur()
					m.activeScreen = screenDashboard
					return m, nil
				case "esc":
					m.pendingMARC = nil
					m.keywordsInput.Blur()
					m.subjectInput.Blur()
					m.replyEditInput.Blur()
					m.statusMsg = "Rejected generated MARC"
					return m, m.strategyInput.Focus()
				}
				return m, m.updateFocusedEditInput(msg)
			} else if !m.generatingMARC {
				switch msg.String() {
				case "esc":
					m.activeScreen = screenDashboard
					return m, nil
				case "ctrl+s":
					prompt := strings.TrimSpace(m.strategyInput.Value())
					if prompt != "" {
						m.generatingMARC = true
						m.genErr = ""
						m.statusMsg = "Generating MARC via OpenRouter Responses API (with completions fallback)..."
						return m, generateMARCCmd(m.cfg, prompt)
					}
				}
				var cmd tea.Cmd
				m.strategyInput, cmd = m.strategyInput.Update(msg)
				return m, cmd
			}

		case screenEditMARC:
			if m.editingMARC != nil {
				switch msg.String() {
				case "tab":
					return m, m.setEditFocus(m.editFocus + 1)
				case "shift+tab":
					return m, m.setEditFocus(m.editFocus - 1)
				case "ctrl+t":
					if m.editMatchMode == "all" {
						m.editMatchMode = "any"
					} else {
						m.editMatchMode = "all"
					}
					m.statusMsg = "Match mode set to " + strings.ToUpper(m.editMatchMode)
					return m, nil
				case "ctrl+s":
					kws := parseKeywordsCSV(m.keywordsInput.Value())
					if len(kws) == 0 {
						m.statusMsg = "At least one keyword is required"
						return m, nil
					}
					subjectPrefix := m.subjectInput.Value()
					if strings.TrimSpace(subjectPrefix) == "" {
						subjectPrefix = "RE: "
					}
					editedMsg := strings.TrimSpace(m.replyEditInput.Value())
					if editedMsg == "" {
						m.statusMsg = "Auto-reply message cannot be empty"
						return m, nil
					}
					m.editingMARC.Keywords = kws
					m.editingMARC.MatchMode = m.editMatchMode
					m.editingMARC.ReplySubjectPrefix = subjectPrefix
					m.editingMARC.AutoReplyMessage = editedMsg
					path, err := marc.WriteFile(m.editingMARC)
					if err != nil {
						m.statusMsg = "Failed to save MARC: " + err.Error()
						return m, nil
					}
					_ = m.store.UpsertMARC(m.editingMARC, path)
					m.marcs, _ = m.store.ListMARCs()
					m.statusMsg = "Updated " + path
					m.editingMARC = nil
					m.keywordsInput.Blur()
					m.subjectInput.Blur()
					m.replyEditInput.Blur()
					m.activeScreen = screenDashboard
					return m, nil
				case "esc":
					m.editingMARC = nil
					m.keywordsInput.Blur()
					m.subjectInput.Blur()
					m.replyEditInput.Blur()
					m.activeScreen = screenDashboard
					m.statusMsg = "Cancelled edit"
					return m, nil
				}
				return m, m.updateFocusedEditInput(msg)
			}

		case screenSettings:
			switch msg.String() {
			case "esc":
				m.activeScreen = screenDashboard
				return m, nil
			case "tab", "down":
				m.settingsInputs[m.settingsFocus].Blur()
				m.settingsFocus = (m.settingsFocus + 1) % len(m.settingsInputs)
				m.settingsInputs[m.settingsFocus].Focus()
				return m, nil
			case "shift+tab", "up":
				m.settingsInputs[m.settingsFocus].Blur()
				m.settingsFocus = (m.settingsFocus - 1 + len(m.settingsInputs)) % len(m.settingsInputs)
				m.settingsInputs[m.settingsFocus].Focus()
				return m, nil
			case "ctrl+p":
				if m.cfg.Incoming.Protocol == config.ProtocolIMAP {
					m.cfg.Incoming.Protocol = config.ProtocolPOP3
					m.settingsInputs[2].SetValue("995")
				} else {
					m.cfg.Incoming.Protocol = config.ProtocolIMAP
					m.settingsInputs[2].SetValue("993")
				}
				m.statusMsg = "Protocol switched to " + strings.ToUpper(string(m.cfg.Incoming.Protocol))
				return m, nil
			case "ctrl+t":
				m.cfg.Incoming.UseTLS = !m.cfg.Incoming.UseTLS
				m.cfg.SMTP.UseTLS = m.cfg.Incoming.UseTLS
				m.statusMsg = fmt.Sprintf("TLS set to %v", m.cfg.Incoming.UseTLS)
				return m, nil
			case "ctrl+m":
				m.activeScreen = screenModelPicker
				m.modelSearch.Focus()
				return m, loadModelsCmd(m.cfg.OpenRouterAPIKey)
			case "ctrl+s", "enter":
				m.applySettingsInputs()
				_ = config.Save(m.cfg)
				m.statusMsg = "Settings saved to ~/.mars/config.json"
				m.activeScreen = screenDashboard
				return m, nil
			}
			var cmd tea.Cmd
			m.settingsInputs[m.settingsFocus], cmd = m.settingsInputs[m.settingsFocus].Update(msg)
			return m, cmd

		case screenMassPickCSV:
			const listHeight = 12
			switch msg.String() {
			case "up", "k":
				if m.massFileCursor > 0 {
					m.massFileCursor--
					if m.massFileCursor < m.massFileScroll {
						m.massFileScroll = m.massFileCursor
					}
				}
			case "down", "j":
				if m.massFileCursor < len(m.massEntries)-1 {
					m.massFileCursor++
					if m.massFileCursor >= m.massFileScroll+listHeight {
						m.massFileScroll = m.massFileCursor - listHeight + 1
					}
				}
			case "pgup":
				m.massFileCursor = max(0, m.massFileCursor-listHeight)
				m.massFileScroll = max(0, m.massFileCursor)
			case "pgdown":
				if len(m.massEntries) > 0 {
					m.massFileCursor = min(len(m.massEntries)-1, m.massFileCursor+listHeight)
					if m.massFileCursor >= m.massFileScroll+listHeight {
						m.massFileScroll = m.massFileCursor - listHeight + 1
					}
				}
			case "backspace":
				parent := filepath.Dir(m.massDir)
				if parent != m.massDir {
					m.massDir = parent
					m.loadMassDir()
				}
			case "h", "~":
				if home, err := os.UserHomeDir(); err == nil {
					m.massDir = home
					m.loadMassDir()
				}
			case ".":
				if cwd, err := os.Getwd(); err == nil {
					m.massDir = cwd
					m.loadMassDir()
				}
			case "f":
				m.massShowAll = !m.massShowAll
				m.loadMassDir()
			case "enter":
				if len(m.massEntries) > 0 && m.massFileCursor < len(m.massEntries) {
					entry := m.massEntries[m.massFileCursor]
					if entry.isDir {
						m.massDir = entry.path
						m.loadMassDir()
					} else {
						data, err := mass.ParseCSVFile(entry.path)
						if err != nil {
							m.massErr = err.Error()
							m.statusMsg = "Failed to load CSV: " + err.Error()
							return m, nil
						}
						m.massCSV = data
						m.massErr = ""
						m.massEmailCol = data.SuggestedEmailCol
						m.massColCursor = 0
						m.massColScroll = 0
						m.massColSelected = make(map[int]bool, len(data.Headers))
						for i := range data.Headers {
							m.massColSelected[i] = true
						}
						m.activeScreen = screenMassColumns
						if m.massEmailCol >= 0 {
							m.statusMsg = fmt.Sprintf("Loaded %s (%d rows) — mandatory Email column auto-detected: %s", filepath.Base(entry.path), len(data.Rows), data.Headers[m.massEmailCol])
						} else {
							m.statusMsg = fmt.Sprintf("Loaded %s (%d rows) — press [e] on the mandatory Email column", filepath.Base(entry.path), len(data.Rows))
						}
					}
				}
			case "esc", "q":
				m.activeScreen = screenDashboard
				m.statusMsg = "Returned to dashboard"
			}
			return m, nil

		case screenMassColumns:
			if m.massCSV == nil {
				m.activeScreen = screenMassPickCSV
				return m, nil
			}
			const colListHeight = 12
			totalCols := len(m.massCSV.Headers)
			switch msg.String() {
			case "up", "k":
				if m.massColCursor > 0 {
					m.massColCursor--
					if m.massColCursor < m.massColScroll {
						m.massColScroll = m.massColCursor
					}
				}
			case "down", "j":
				if m.massColCursor < totalCols-1 {
					m.massColCursor++
					if m.massColCursor >= m.massColScroll+colListHeight {
						m.massColScroll = m.massColCursor - colListHeight + 1
					}
				}
			case "e", "m":
				if totalCols > 0 {
					m.massEmailCol = m.massColCursor
					if m.massColSelected == nil {
						m.massColSelected = make(map[int]bool)
					}
					m.massColSelected[m.massColCursor] = true
					m.massErr = ""
					m.statusMsg = fmt.Sprintf("Mandatory Email column set to %q (%d valid recipient emails)", m.massCSV.Headers[m.massEmailCol], mass.CountValidEmails(m.massCSV, m.massEmailCol))
				}
			case " ":
				if totalCols > 0 {
					if m.massColCursor == m.massEmailCol {
						m.statusMsg = "Email column is mandatory and remains selected"
						return m, nil
					}
					if m.massColSelected == nil {
						m.massColSelected = make(map[int]bool)
					}
					m.massColSelected[m.massColCursor] = !m.massColSelected[m.massColCursor]
					m.statusMsg = fmt.Sprintf("%d column(s) selected for template generation", len(m.selectedMassColumns()))
				}
			case "a":
				if totalCols > 0 {
					allNonEmailSelected := true
					for i := 0; i < totalCols; i++ {
						if i != m.massEmailCol && !m.massColSelected[i] {
							allNonEmailSelected = false
							break
						}
					}
					target := !allNonEmailSelected
					for i := 0; i < totalCols; i++ {
						if i == m.massEmailCol {
							m.massColSelected[i] = true
						} else {
							m.massColSelected[i] = target
						}
					}
					m.statusMsg = fmt.Sprintf("%d column(s) selected for template generation", len(m.selectedMassColumns()))
				}
			case "enter":
				if m.massEmailCol < 0 || m.massEmailCol >= totalCols {
					m.massErr = "Select a mandatory Email column first by highlighting it and pressing [e]"
					m.statusMsg = m.massErr
					return m, nil
				}
				valid := mass.CountValidEmails(m.massCSV, m.massEmailCol)
				if valid == 0 {
					m.massErr = fmt.Sprintf("No valid email addresses found in column %q", m.massCSV.Headers[m.massEmailCol])
					m.statusMsg = m.massErr
					return m, nil
				}
				m.massErr = ""
				m.massPromptInput.SetWidth(max(40, m.width-12))
				m.activeScreen = screenMassPrompt
				m.statusMsg = "Describe your mass email prompt, then press [Ctrl+S] to generate subject & template"
				return m, m.massPromptInput.Focus()
			case "esc":
				m.activeScreen = screenMassPickCSV
				m.massErr = ""
				m.statusMsg = "Choose a CSV file"
			}
			return m, nil

		case screenMassPrompt:
			if m.massGenerating {
				return m, nil
			}
			switch msg.String() {
			case "esc":
				m.massPromptInput.Blur()
				m.massErr = ""
				m.activeScreen = screenMassColumns
				m.statusMsg = "Select mandatory email column and template columns"
				return m, nil
			case "ctrl+s":
				prompt := strings.TrimSpace(m.massPromptInput.Value())
				if prompt == "" {
					m.massErr = "Enter a prompt describing the subject and email you want to generate"
					m.statusMsg = m.massErr
					return m, nil
				}
				if strings.TrimSpace(m.cfg.OpenRouterAPIKey) == "" || strings.TrimSpace(m.cfg.SelectedModel) == "" {
					m.massErr = "Configure OpenRouter API key and model in Settings before generating"
					m.statusMsg = m.massErr
					return m, nil
				}
				cols := m.selectedMassColumns()
				sampleRow := mass.SampleRowMap(m.massCSV, cols)
				m.massGenerating = true
				m.massErr = ""
				m.statusMsg = "Generating subject and templated mass email via OpenRouter..."
				return m, generateMassEmailCmd(m.cfg, prompt, cols, sampleRow)
			}
			var cmd tea.Cmd
			m.massPromptInput, cmd = m.massPromptInput.Update(msg)
			return m, cmd

		case screenMassEditTemplate:
			switch msg.String() {
			case "tab":
				return m, m.setMassTemplateFocus(m.massTmplFocus + 1)
			case "shift+tab":
				return m, m.setMassTemplateFocus(m.massTmplFocus - 1)
			case "ctrl+s":
				subjTmpl := strings.TrimSpace(m.massSubjectInput.Value())
				bodyTmpl := strings.TrimSpace(m.massBodyInput.Value())
				items, skipped, err := mass.BuildItems(m.massCSV, m.massEmailCol, m.selectedMassColumns(), subjTmpl, bodyTmpl)
				if err != nil {
					m.massErr = err.Error()
					m.statusMsg = err.Error()
					return m, nil
				}
				m.massErr = ""
				m.massItems = items
				m.massSkippedCount = skipped
				m.massSelected = make(map[int]bool, len(items))
				for _, it := range items {
					m.massSelected[it.RowNumber] = true
				}
				m.massReviewPage = 0
				m.massReviewCursor = 0
				m.massPreviewOpen = false
				m.massSending = false
				m.massSendDone = false
				m.massSendErr = ""
				m.massLogs = nil
				m.massSubjectInput.Blur()
				m.massBodyInput.Blur()
				m.activeScreen = screenMassReview
				m.statusMsg = fmt.Sprintf("Prepared %d recipient(s). Review & press [Enter] to send (1–2m random delay)", len(items))
				return m, nil
			case "esc":
				m.massSubjectInput.Blur()
				m.massBodyInput.Blur()
				m.massErr = ""
				m.activeScreen = screenMassPrompt
				m.statusMsg = "Edit campaign prompt ([Ctrl+S] to regenerate)"
				return m, m.massPromptInput.Focus()
			}
			return m, m.updateFocusedMassTemplateInput(msg)

		case screenMassReview:
			if m.massSending {
				if msg.String() == "esc" {
					if m.massSendCancel != nil {
						m.massSendCancel()
					}
					m.statusMsg = "Cancelling mass email campaign..."
				}
				return m, nil
			}
			if m.massSendDone {
				switch msg.String() {
				case "enter", "esc", "q":
					m.massSendDone = false
					m.massSendErr = ""
					m.activeScreen = screenDashboard
					m.statusMsg = "Returned to dashboard"
					return m, nil
				}
				return m, nil
			}
			if m.massPreviewOpen {
				switch msg.String() {
				case "v", "esc", "enter":
					m.massPreviewOpen = false
				}
				return m, nil
			}
			const perPage = 5
			totalPages := max(1, (len(m.massItems)+perPage-1)/perPage)
			if m.massReviewCursor >= len(m.massItems) && len(m.massItems) > 0 {
				m.massReviewCursor = len(m.massItems) - 1
			}
			switch msg.String() {
			case "up", "k":
				if m.massReviewCursor > 0 {
					m.massReviewCursor--
					m.massReviewPage = m.massReviewCursor / perPage
				}
			case "down", "j":
				if m.massReviewCursor < len(m.massItems)-1 {
					m.massReviewCursor++
					m.massReviewPage = m.massReviewCursor / perPage
				}
			case "left", "p", "pgup":
				if m.massReviewPage > 0 {
					m.massReviewPage--
					m.massReviewCursor = m.massReviewPage * perPage
				}
			case "right", "n", "pgdown":
				if m.massReviewPage < totalPages-1 {
					m.massReviewPage++
					m.massReviewCursor = m.massReviewPage * perPage
				}
			case " ":
				if len(m.massItems) > 0 && m.massReviewCursor >= 0 && m.massReviewCursor < len(m.massItems) {
					if m.massSelected == nil {
						m.massSelected = make(map[int]bool)
					}
					rn := m.massItems[m.massReviewCursor].RowNumber
					m.massSelected[rn] = !m.massSelected[rn]
					m.statusMsg = fmt.Sprintf("%d of %d recipient(s) selected to send", len(m.selectedMassItems()), len(m.massItems))
				}
			case "a":
				if len(m.massItems) > 0 {
					if m.massSelected == nil {
						m.massSelected = make(map[int]bool)
					}
					allSelected := len(m.selectedMassItems()) == len(m.massItems)
					for _, it := range m.massItems {
						m.massSelected[it.RowNumber] = !allSelected
					}
					m.statusMsg = fmt.Sprintf("%d of %d recipient(s) selected to send", len(m.selectedMassItems()), len(m.massItems))
				}
			case "v":
				if len(m.massItems) > 0 {
					m.massPreviewOpen = true
				}
			case "e", "backspace":
				m.activeScreen = screenMassEditTemplate
				m.statusMsg = "Editing subject & message templates ([Ctrl+S] update recipients)"
				return m, m.setMassTemplateFocus(0)
			case "enter":
				selected := m.selectedMassItems()
				if len(selected) == 0 {
					m.statusMsg = "No recipients selected — press [Space] to toggle or [a] for all"
					return m, nil
				}
				if strings.TrimSpace(m.cfg.SMTP.Host) == "" || strings.TrimSpace(m.cfg.SMTP.FromEmail) == "" {
					m.statusMsg = "Configure SMTP settings before sending mass emails ([Esc] -> [s] Settings)"
					return m, nil
				}
				return m, m.startSendMass(selected)
			case "esc", "q":
				m.activeScreen = screenDashboard
				m.statusMsg = "Returned to dashboard (mass campaign not sent)"
			}
			return m, nil
		}

	default:
		var cmd tea.Cmd
		switch m.activeScreen {
		case screenAuth:
			m.authInput, cmd = m.authInput.Update(msg)
		case screenModelPicker:
			m.modelSearch, cmd = m.modelSearch.Update(msg)
		case screenGenerateMARC:
			if m.pendingMARC != nil {
				cmd = m.updateFocusedEditInput(msg)
			} else if !m.generatingMARC {
				m.strategyInput, cmd = m.strategyInput.Update(msg)
			}
		case screenEditMARC:
			cmd = m.updateFocusedEditInput(msg)
		case screenSettings:
			if m.settingsFocus >= 0 && m.settingsFocus < len(m.settingsInputs) {
				m.settingsInputs[m.settingsFocus], cmd = m.settingsInputs[m.settingsFocus].Update(msg)
			}
		case screenMassPrompt:
			if !m.massGenerating {
				m.massPromptInput, cmd = m.massPromptInput.Update(msg)
			}
		case screenMassEditTemplate:
			cmd = m.updateFocusedMassTemplateInput(msg)
		}
		return m, cmd
	}
	return m, nil
}

func (m *model) setEditFocus(next int) tea.Cmd {
	m.editFocus = ((next % 3) + 3) % 3
	m.keywordsInput.Blur()
	m.subjectInput.Blur()
	m.replyEditInput.Blur()
	switch m.editFocus {
	case 0:
		return m.keywordsInput.Focus()
	case 1:
		return m.subjectInput.Focus()
	default:
		return m.replyEditInput.Focus()
	}
}

func (m *model) updateFocusedEditInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch m.editFocus {
	case 0:
		m.keywordsInput, cmd = m.keywordsInput.Update(msg)
	case 1:
		m.subjectInput, cmd = m.subjectInput.Update(msg)
	default:
		m.replyEditInput, cmd = m.replyEditInput.Update(msg)
	}
	return cmd
}

func (m *model) startSync(fullResync bool) tea.Cmd {
	m.syncing = true
	m.syncErr = ""
	m.syncLogs = nil
	m.scanResult = nil
	m.lastEvent = mail.ProgressEvent{}
	ch := make(chan mail.ProgressEvent, 256)
	m.syncCh = ch
	dbg := m.debugMode
	cfgCopy := m.cfg
	stRef := m.store
	maxFetch := mail.DefaultFetchNewLimit
	if fullResync {
		maxFetch = 0
		m.statusMsg = "Starting full mail scan (all messages)..."
	} else {
		m.statusMsg = fmt.Sprintf("Fetching up to latest %d new messages...", maxFetch)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		_, _ = mail.ScanSyncWithOptions(ctx, cfgCopy, stRef, ch, mail.SyncOptions{
			Debug:      dbg,
			FullResync: fullResync,
			MaxFetch:   maxFetch,
			LogFunc: func(line string) {
				if dbg {
					appendDebugLog(line)
				}
			},
		})
		close(ch)
	}()
	return waitForSyncProgress(ch)
}

func replyKey(it mail.PendingReply) string {
	return fmt.Sprintf("%s|%s|%d", it.Rule.Slug, it.Mailbox, it.Message.UID)
}

func (m *model) startSendReplies(items []mail.PendingReply) tea.Cmd {
	batch := make([]mail.PendingReply, len(items))
	copy(batch, items)
	m.sendBatch = batch
	m.sendingReplies = true
	m.sendDone = false
	m.sendErr = ""
	m.lastEvent = mail.ProgressEvent{}
	ch := make(chan mail.ProgressEvent, 256)
	m.syncCh = ch
	dbg := m.debugMode
	smtpCfg := m.cfg.SMTP
	stRef := m.store
	timeout := max(15*time.Minute, time.Duration(len(batch)+1)*10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	m.sendCancel = cancel
	m.statusMsg = fmt.Sprintf("Starting reply dispatch for %d selected message(s) (5s between messages)...", len(batch))
	go func() {
		defer cancel()
		defer close(ch)
		_ = mail.SendPendingReplies(ctx, smtpCfg, stRef, batch, nil, ch, mail.SendOptions{
			Debug: dbg,
			Delay: mail.DefaultReplyDelay,
			LogFunc: func(line string) {
				if dbg {
					appendDebugLog(line)
				}
			},
		})
	}()
	return waitForSendProgress(ch)
}

func (m *model) rebuildReviewRules() {
	if m.scanResult == nil {
		m.reviewRules = nil
		return
	}
	seen := make(map[string]struct{})
	var rules []string
	for _, it := range m.scanResult.PendingReplies {
		if _, ok := seen[it.Rule.Slug]; !ok {
			seen[it.Rule.Slug] = struct{}{}
			rules = append(rules, it.Rule.Slug)
		}
	}
	m.reviewRules = rules
}

func (m *model) filteredReviewReplies() []mail.PendingReply {
	if m.scanResult == nil {
		return nil
	}
	if m.reviewMARCFilter <= 0 || m.reviewMARCFilter > len(m.reviewRules) {
		return m.scanResult.PendingReplies
	}
	targetSlug := m.reviewRules[m.reviewMARCFilter-1]
	var out []mail.PendingReply
	for _, it := range m.scanResult.PendingReplies {
		if it.Rule.Slug == targetSlug {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) selectedReviewReplies() []mail.PendingReply {
	items := m.filteredReviewReplies()
	var out []mail.PendingReply
	for _, it := range items {
		if m.reviewSelected[replyKey(it)] {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) removeSentBatchFromScan() {
	if m.scanResult == nil || len(m.sendBatch) == 0 {
		return
	}
	sentIDs := make(map[string]struct{}, len(m.sendBatch))
	for _, it := range m.sendBatch {
		k := replyKey(it)
		sentIDs[k] = struct{}{}
		delete(m.reviewSelected, k)
	}
	var remaining []mail.PendingReply
	remainingSlugs := make(map[string]bool)
	for _, it := range m.scanResult.PendingReplies {
		k := replyKey(it)
		if _, ok := sentIDs[k]; !ok {
			remaining = append(remaining, it)
			remainingSlugs[it.Rule.Slug] = true
		}
	}
	completedSlugs := make(map[string]bool)
	for _, it := range m.sendBatch {
		if !remainingSlugs[it.Rule.Slug] {
			completedSlugs[it.Rule.Slug] = true
		}
	}
	if len(completedSlugs) > 0 {
		mail.CommitCursorsForSlugs(m.store, m.scanResult.CursorUpdates, completedSlugs)
	}
	m.scanResult.PendingReplies = remaining
	m.sendBatch = nil
	m.rebuildReviewRules()
	m.reviewMARCFilter = 0
	m.reviewCursor = 0
}

func (m *model) reviewHeaderLabel() string {
	if m.scanResult == nil {
		return ""
	}
	if len(m.reviewRules) == 1 || (m.reviewMARCFilter > 0 && m.reviewMARCFilter <= len(m.reviewRules)) {
		items := m.filteredReviewReplies()
		if len(items) > 0 {
			return fmt.Sprintf("MARC Config: %s (%s.marc)", items[0].Rule.Name, items[0].Rule.Slug)
		}
	}
	return fmt.Sprintf("All Matched MARC Configs (%d rules)", len(m.reviewRules))
}

func (m *model) applySettingsInputs() {
	m.cfg.OpenRouterAPIKey = strings.TrimSpace(m.settingsInputs[0].Value())
	m.cfg.Incoming.Host = strings.TrimSpace(m.settingsInputs[1].Value())
	if p, err := strconv.Atoi(strings.TrimSpace(m.settingsInputs[2].Value())); err == nil && p > 0 {
		m.cfg.Incoming.Port = p
	}
	m.cfg.Incoming.Username = strings.TrimSpace(m.settingsInputs[3].Value())
	m.cfg.Incoming.Password = m.settingsInputs[4].Value()
	m.cfg.Incoming.Mailbox = strings.TrimSpace(m.settingsInputs[5].Value())
	m.cfg.SMTP.Host = strings.TrimSpace(m.settingsInputs[6].Value())
	if p, err := strconv.Atoi(strings.TrimSpace(m.settingsInputs[7].Value())); err == nil && p > 0 {
		m.cfg.SMTP.Port = p
	}
	m.cfg.SMTP.FromName = strings.TrimSpace(m.settingsInputs[8].Value())
	m.cfg.SMTP.FromEmail = strings.TrimSpace(m.settingsInputs[9].Value())
	m.cfg.SMTP.Username = strings.TrimSpace(m.settingsInputs[10].Value())
	m.cfg.SMTP.Password = m.settingsInputs[11].Value()
	if r, err := strconv.Atoi(strings.TrimSpace(m.settingsInputs[12].Value())); err == nil && r >= 0 {
		m.cfg.Retry.MaxRetries = r
	}
	if b, err := strconv.Atoi(strings.TrimSpace(m.settingsInputs[13].Value())); err == nil && b > 0 {
		m.cfg.Retry.InitialBackoffMs = b
	}
	if c, err := strconv.Atoi(strings.TrimSpace(m.settingsInputs[14].Value())); err == nil && c > 0 {
		m.cfg.Retry.MaxBackoffMs = c
	}
}

func (m *model) filterModels() {
	q := strings.ToLower(strings.TrimSpace(m.modelSearch.Value()))
	if q == "" {
		m.filtered = m.models
		m.selectedIdx = 0
		return
	}
	var out []openrouter.Model
	for _, mod := range m.models {
		if strings.Contains(strings.ToLower(mod.ID+" "+mod.Name), q) {
			out = append(out, mod)
		}
	}
	m.filtered = out
	m.selectedIdx = 0
}

func (m model) View() string {
	panelWidth := max(40, m.width-2)
	contentWidth := max(36, m.width-8)
	panel := panelBorder.Width(panelWidth)

	header := lipgloss.NewStyle().Width(max(40, m.width)).Render(
		titleStyle.Render("MARS · Mail Auto Reply Service") + "  " +
			lipgloss.NewStyle().Foreground(mutedText).Render(fmt.Sprintf("Model: %s · Replies sent: %d · Mass sent: %d", m.cfg.SelectedModel, m.totalReplies, m.totalMassSent)),
	)

	var body string
	switch m.activeScreen {
	case screenAuth:
		oauthSection := "Press [o] to start OAuth2 PKCE login, or paste an OpenRouter API key:"
		if m.oauthURL != "" {
			oauthSection = "Authorize MARS in your browser using this URL:\n" + m.oauthURL + "\n\nWaiting for localhost callback (or paste a key below):"
		}
		body = panel.Render(fmt.Sprintf(
			"Step 1 · OpenRouter OAuth2 Authentication\n\n%s\n\n%s\n\n[o] OAuth2 PKCE  [Enter] Continue with Key",
			oauthSection,
			m.authInput.View(),
		))
	case screenModelPicker:
		var lines []string
		limit := min(10, len(m.filtered))
		for i := 0; i < limit; i++ {
			prefix := "  "
			if i == m.selectedIdx {
				prefix = "> "
			}
			lines = append(lines, fmt.Sprintf("%s%s (%dk ctx)", prefix, m.filtered[i].ID, m.filtered[i].ContextLength/1000))
		}
		if len(lines) == 0 {
			lines = append(lines, "  (no matching models)")
		}
		body = panel.Render(fmt.Sprintf(
			"Step 2 · Select OpenRouter Model\n\nSearch: %s\n\n%s\n\n[↑/↓] Navigate  [Enter] Select",
			m.modelSearch.View(),
			strings.Join(lines, "\n"),
		))
	case screenDashboard:
		var rows []string
		rowStyle := lipgloss.NewStyle().Width(contentWidth)
		for i, r := range m.marcs {
			cursor := "  "
			if i == m.marcCursor {
				cursor = "> "
			}
			state := lipgloss.NewStyle().Foreground(greenText).Render("ACTIVE")
			if !r.Enabled {
				state = lipgloss.NewStyle().Foreground(amberText).Render("PAUSED")
			}
			repliesCount, _ := m.store.CountRepliesForMARC(r.Slug)
			mode := "all"
			if loaded, readErr := marc.ReadFile(r.FilePath); readErr == nil {
				mode = loaded.EffectiveMatchMode()
			}
			row := fmt.Sprintf("%s[%s] %s (%s) · replies sent: %d · mode: %s · keywords: %s", cursor, state, r.Name, r.Slug+".marc", repliesCount, mode, strings.Join(r.Keywords, ", "))
			rows = append(rows, rowStyle.Render(row))
		}
		if len(rows) == 0 {
			rows = append(rows, "No MARC configurations yet. Press [n] to generate one with AI.")
		}
		diagSection := ""
		if m.syncErr != "" {
			diagSection += "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("Sync Error: "+m.syncErr)
		}
		if m.debugMode {
			logLines := m.syncLogs
			if len(logLines) > 12 {
				logLines = logLines[len(logLines)-12:]
			}
			logBody := "(press [f] to run sync and stream diagnostic trace; also saved to ~/.mars/debug.log)"
			if len(logLines) > 0 {
				var wrapped []string
				logStyle := lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth)
				for _, l := range logLines {
					wrapped = append(wrapped, logStyle.Render(l))
				}
				logBody = strings.Join(wrapped, "\n")
			}
			diagSection += "\n\n" + lipgloss.NewStyle().Foreground(amberText).Render("Diagnostic Log (--debug)") + "\n" + logBody
		}
		body = panel.Render(fmt.Sprintf(
			"Active MARC Configurations (~/.mars/marcs · SQLite ~/.mars/mars.db)\n\n%s%s\n\n[↑/↓] Select  [Space] Toggle  [v] View .marc  [e] Edit  [d] Delete  [n] New MARC  [b] Bulk Email  [f] Fetch New (200)  [F] Full Resync  [s] Settings  [m] Model  [q] Quit",
			strings.Join(rows, "\n"),
			diagSection,
		))
	case screenReviewReplies:
		const perPage = 5
		items := m.filteredReviewReplies()
		selectedCount := len(m.selectedReviewReplies())
		totalPages := max(1, (len(items)+perPage-1)/perPage)
		pageIdx := m.reviewPage
		if pageIdx >= totalPages {
			pageIdx = totalPages - 1
		}
		if pageIdx < 0 {
			pageIdx = 0
		}

		headerInfo := lipgloss.NewStyle().Width(contentWidth).Render(fmt.Sprintf(
			"%s · Matched: %d · Selected: %d",
			m.reviewHeaderLabel(),
			len(items),
			selectedCount,
		))

		if m.sendingReplies {
			progressText := lipgloss.NewStyle().Foreground(amberText).Width(contentWidth).Render(
				fmt.Sprintf("Sending %d selected message(s) with 5s interval between messages to avoid spam filters...\n\n%s",
					len(m.sendBatch),
					m.statusMsg,
				),
			)
			body = panel.Render(fmt.Sprintf(
				"Sending Auto-Replies\n\n%s\n\n%s\n\n[Esc] Abort Sending",
				headerInfo,
				progressText,
			))
		} else if m.sendDone {
			resultStyle := lipgloss.NewStyle().Foreground(greenText).Width(contentWidth)
			resultText := m.statusMsg
			if m.sendErr != "" {
				resultStyle = lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth)
				resultText = "Completed with error: " + m.sendErr
			}
			body = panel.Render(fmt.Sprintf(
				"Auto-Reply Dispatch Complete\n\n%s\n\n%s\n\n[Enter/Esc] Back",
				headerInfo,
				resultStyle.Render(resultText),
			))
		} else {
			start := pageIdx * perPage
			end := min(len(items), start+perPage)
			rowStyle := lipgloss.NewStyle().Width(contentWidth)
			var msgRows []string
			for i := start; i < end; i++ {
				it := items[i]
				cursor := "  "
				if i == m.reviewCursor {
					cursor = "> "
				}
				check := "[ ]"
				if m.reviewSelected[replyKey(it)] {
					check = "[x]"
				}
				fromClean := cleanAndClip(it.Message.From, max(28, contentWidth-16))
				subjClean := cleanAndClip(it.Message.Subject, max(56, contentWidth*2-18))
				ruleTag := ""
				if len(m.reviewRules) > 1 && m.reviewMARCFilter == 0 {
					ruleTag = " [" + it.Rule.Slug + "]"
				}
				entry := fmt.Sprintf("%s%s %d. From: %s%s\n         Subject: %s", cursor, check, i+1, fromClean, ruleTag, subjClean)
				msgRows = append(msgRows, rowStyle.Render(entry))
			}
			if len(msgRows) == 0 {
				msgRows = append(msgRows, "No matching messages queued.")
			}
			pageLine := fmt.Sprintf("Page %d/%d · Showing %d-%d of %d (5 per page)", pageIdx+1, totalPages, start+1, end, len(items))
			if len(items) == 0 {
				pageLine = "Page 1/1 · 0 messages"
			}
			filterHint := ""
			if len(m.reviewRules) > 1 {
				filterHint = "  [Tab] Switch MARC"
			}
			body = panel.Render(fmt.Sprintf(
				"Scan Results · Select Messages & Press [Enter] to Send (5s Delay)\n\n%s\n%s\n\n%s\n\n[↑/↓] Move  [Space] Toggle  [a] All/None  [←/→ or p/n] Page%s  [Enter] Send Selected  [Esc] Back",
				headerInfo,
				lipgloss.NewStyle().Foreground(mutedText).Render(pageLine),
				strings.Join(msgRows, "\n\n"),
				filterHint,
			))
		}
	case screenInspectMARC:
		wrappedYAML := lipgloss.NewStyle().Width(contentWidth).Render(m.inspectedYAML)
		body = panel.Render(fmt.Sprintf("MARC File Contents\n\n%s\n\n[Esc/Enter] Back", wrappedYAML))
	case screenGenerateMARC:
		if m.pendingMARC != nil {
			kwPrefix, subjPrefix, msgPrefix := "  ", "  ", "  "
			switch m.editFocus {
			case 0:
				kwPrefix = "> "
			case 1:
				subjPrefix = "> "
			default:
				msgPrefix = "> "
			}
			modeDesc := "ALL (replies only if all keywords match)"
			if m.editMatchMode == "any" {
				modeDesc = "ANY (replies if any keyword matches)"
			}
			meta := lipgloss.NewStyle().Width(contentWidth).Render(fmt.Sprintf(
				"Name: %s\nCooldown Hours: %d\nMatch Mode: %s  ([Ctrl+T] Toggle all/any)",
				m.pendingMARC.Name,
				m.pendingMARC.CooldownHours,
				modeDesc,
			))
			body = panel.Render(fmt.Sprintf(
				"Review & Edit Generated MARC Configuration\n\n%s\n\n%sKeywords (comma-separated):\n%s\n\n%sReply Subject Prefix (default \"RE: \", prepended to incoming subject):\n%s\n\n%sAuto-Reply Message (editable, wraps automatically):\n%s\n\n[Tab] Switch Field  [Ctrl+T] Toggle all/any  [Ctrl+S] Confirm & Save  [Esc] Reject",
				meta,
				kwPrefix,
				m.keywordsInput.View(),
				subjPrefix,
				m.subjectInput.View(),
				msgPrefix,
				m.replyEditInput.View(),
			))
		} else if m.generatingMARC {
			body = panel.Render("Generating MARC configuration via OpenRouter Responses API (with completions fallback)...\n\nPlease wait.")
		} else {
			errBanner := ""
			if m.genErr != "" {
				errBanner = "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("Generation failed: "+m.genErr)
			}
			body = panel.Render(fmt.Sprintf(
				"New MARC Strategy Prompt (Multi-line text wrapping)\n\n%s%s\n\n[Ctrl+S] Generate MARC  [Esc] Back",
				m.strategyInput.View(),
				errBanner,
			))
		}
	case screenEditMARC:
		if m.editingMARC != nil {
			kwPrefix, subjPrefix, msgPrefix := "  ", "  ", "  "
			switch m.editFocus {
			case 0:
				kwPrefix = "> "
			case 1:
				subjPrefix = "> "
			default:
				msgPrefix = "> "
			}
			modeDesc := "ALL (replies only if all keywords match)"
			if m.editMatchMode == "any" {
				modeDesc = "ANY (replies if any keyword matches)"
			}
			meta := lipgloss.NewStyle().Width(contentWidth).Render(fmt.Sprintf(
				"Rule: %s (%s.marc)\nMatch Mode: %s  ([Ctrl+T] Toggle all/any)",
				m.editingMARC.Name,
				m.editingMARC.Slug,
				modeDesc,
			))
			body = panel.Render(fmt.Sprintf(
				"Edit MARC Configuration\n\n%s\n\n%sKeywords (comma-separated):\n%s\n\n%sReply Subject Prefix (default \"RE: \", prepended to incoming subject):\n%s\n\n%sAuto-Reply Message (editable, wraps automatically):\n%s\n\n[Tab] Switch Field  [Ctrl+T] Toggle all/any  [Ctrl+S] Save  [Esc] Cancel",
				meta,
				kwPrefix,
				m.keywordsInput.View(),
				subjPrefix,
				m.subjectInput.View(),
				msgPrefix,
				m.replyEditInput.View(),
			))
		}
	case screenSettings:
		labels := []string{
			"OpenRouter API Key",
			"Incoming Host",
			"Incoming Port",
			"Incoming User",
			"Incoming Password",
			"Mailbox Folder",
			"SMTP Host",
			"SMTP Port",
			"SMTP From Name",
			"SMTP From Email",
			"SMTP User",
			"SMTP Password",
			"Max Retries",
			"Initial Backoff (ms)",
			"Max Backoff (ms)",
		}
		var rows []string
		for i, lbl := range labels {
			prefix := "  "
			if i == m.settingsFocus {
				prefix = "> "
			}
			rows = append(rows, fmt.Sprintf("%s%-22s %s", prefix, lbl+":", m.settingsInputs[i].View()))
		}
		body = panel.Render(fmt.Sprintf(
			"Settings (~/.mars/config.json) · Protocol: %s · TLS: %v · Model: %s\n\n%s\n\n[Tab/↑/↓] Navigate  [Ctrl+P] Toggle IMAP/POP3  [Ctrl+T] Toggle TLS  [Ctrl+M] Model Picker  [Ctrl+S/Enter] Save  [Esc] Back",
			strings.ToUpper(string(m.cfg.Incoming.Protocol)),
			m.cfg.Incoming.UseTLS,
			m.cfg.SelectedModel,
			strings.Join(rows, "\n"),
		))
	case screenMassPickCSV:
		const listHeight = 12
		filterLabel := "CSV files & folders"
		if m.massShowAll {
			filterLabel = "All files & folders"
		}
		dirLine := lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth).Render(
			fmt.Sprintf("Directory: %s · Filter: %s ([f] toggle)", m.massDir, filterLabel),
		)
		start := m.massFileScroll
		if start < 0 {
			start = 0
		}
		end := min(len(m.massEntries), start+listHeight)
		rowStyle := lipgloss.NewStyle().Width(contentWidth)
		var entryLines []string
		for i := start; i < end; i++ {
			e := m.massEntries[i]
			cursor := "  "
			if i == m.massFileCursor {
				cursor = "> "
			}
			if e.isDir {
				entryLines = append(entryLines, rowStyle.Render(fmt.Sprintf("%s[DIR]  %s", cursor, e.name)))
			} else {
				entryLines = append(entryLines, rowStyle.Render(fmt.Sprintf("%s[CSV]  %s (%s)", cursor, e.name, formatFileSize(e.size))))
			}
		}
		if len(entryLines) == 0 {
			entryLines = append(entryLines, "  (no CSV files or subdirectories here — press [f] for all files or [Backspace] for parent)")
		}
		errBanner := ""
		if m.massErr != "" {
			errBanner = "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("CSV Error: "+m.massErr)
		}
		body = panel.Render(fmt.Sprintf(
			"Mass Email Step 1/5 · Pick CSV File on Disk\n\n%s\n\n%s%s\n\n[↑/↓] Move  [Enter] Open/Select  [Backspace] Parent Dir  [h] Home  [.] CWD  [f] All/CSV  [Esc] Back",
			dirLine,
			strings.Join(entryLines, "\n"),
			errBanner,
		))
	case screenMassColumns:
		if m.massCSV != nil {
			const colListHeight = 12
			emailBadge := lipgloss.NewStyle().Foreground(amberText).Render("NOT SET (press [e] on the email column)")
			if m.massEmailCol >= 0 && m.massEmailCol < len(m.massCSV.Headers) {
				validCount := mass.CountValidEmails(m.massCSV, m.massEmailCol)
				emailBadge = lipgloss.NewStyle().Foreground(greenText).Render(
					fmt.Sprintf("%s (%d valid emails)", m.massCSV.Headers[m.massEmailCol], validCount),
				)
			}
			meta := lipgloss.NewStyle().Width(contentWidth).Render(fmt.Sprintf(
				"File: %s · Rows: %d · Mandatory Email Column: %s",
				filepath.Base(m.massCSV.FilePath),
				len(m.massCSV.Rows),
				emailBadge,
			))
			start := m.massColScroll
			end := min(len(m.massCSV.Headers), start+colListHeight)
			rowStyle := lipgloss.NewStyle().Width(contentWidth)
			var colRows []string
			for i := start; i < end; i++ {
				h := m.massCSV.Headers[i]
				cursor := "  "
				if i == m.massColCursor {
					cursor = "> "
				}
				check := "[ ]"
				if m.massColSelected[i] {
					check = "[x]"
				}
				tag := "       "
				if i == m.massEmailCol {
					tag = "[EMAIL*]"
				}
				sample := ""
				if len(m.massCSV.Rows) > 0 && i < len(m.massCSV.Rows[0]) {
					sample = cleanAndClip(m.massCSV.Rows[0][i], max(20, contentWidth-36))
				}
				colRows = append(colRows, rowStyle.Render(fmt.Sprintf("%s%s %s %s  (e.g. %s)", cursor, check, tag, h, sample)))
			}
			errBanner := ""
			if m.massErr != "" {
				errBanner = "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("Validation Error: "+m.massErr)
			}
			body = panel.Render(fmt.Sprintf(
				"Mass Email Step 2/5 · Specify Columns & Mandatory Email\n\n%s\n\n%s%s\n\n[↑/↓] Move  [e] Set Mandatory Email  [Space] Toggle Column  [a] All/None  [Enter] Next  [Esc] Back",
				meta,
				strings.Join(colRows, "\n"),
				errBanner,
			))
		}
	case screenMassPrompt:
		cols := m.selectedMassColumns()
		placeholders := make([]string, len(cols))
		for i, c := range cols {
			placeholders[i] = "{{" + c + "}}"
		}
		emailColName := "(unset)"
		if m.massCSV != nil && m.massEmailCol >= 0 && m.massEmailCol < len(m.massCSV.Headers) {
			emailColName = m.massCSV.Headers[m.massEmailCol]
		}
		colInfo := lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth).Render(
			fmt.Sprintf("Mandatory Email: %s\nAvailable Placeholders: %s", emailColName, strings.Join(placeholders, ", ")),
		)
		if m.massGenerating {
			body = panel.Render(fmt.Sprintf(
				"Mass Email Step 3/5 · Generating Subject & Template\n\n%s\n\nGenerating subject line and templated message via OpenRouter (%s)...\nPlease wait.",
				colInfo,
				m.cfg.SelectedModel,
			))
		} else {
			errBanner := ""
			if m.massErr != "" {
				errBanner = "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("Error: "+m.massErr)
			}
			body = panel.Render(fmt.Sprintf(
				"Mass Email Step 3/5 · Campaign Prompt (Multi-line text wrapping)\n\n%s\n\n%s%s\n\n[Ctrl+S] Generate Subject & Template  [Esc] Back to Columns",
				colInfo,
				m.massPromptInput.View(),
				errBanner,
			))
		}
	case screenMassEditTemplate:
		subjPrefix, bodyPrefix := "  ", "  "
		if m.massTmplFocus == 0 {
			subjPrefix = "> "
		} else {
			bodyPrefix = "> "
		}
		cols := m.selectedMassColumns()
		placeholders := make([]string, len(cols))
		for i, c := range cols {
			placeholders[i] = "{{" + c + "}}"
		}
		previewBlock := "(no CSV sample row)"
		if m.massCSV != nil && len(m.massCSV.Rows) > 0 {
			pSubj := mass.RenderTemplate(m.massSubjectInput.Value(), m.massCSV.Headers, m.massCSV.Rows[0], cols)
			pBody := mass.RenderTemplate(m.massBodyInput.Value(), m.massCSV.Headers, m.massCSV.Rows[0], cols)
			previewBlock = lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth).Render(
				fmt.Sprintf("Row 1 Preview Subject: %s\nRow 1 Preview Body:\n%s", cleanAndClip(pSubj, max(30, contentWidth-24)), strings.TrimSpace(pBody)),
			)
		}
		errBanner := ""
		if m.massErr != "" {
			errBanner = "\n\n" + lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth).Render("Template Error: "+m.massErr)
		}
		body = panel.Render(fmt.Sprintf(
			"Mass Email Step 4/5 · Review & Edit Subject / Message Template\n\nPlaceholders: %s\n\n%sSubject Template:\n%s\n\n%sMessage Body Template (wraps automatically):\n%s\n\n%s%s\n\n[Tab] Switch Subject/Body  [Ctrl+S] Build & Review Recipients  [Esc] Back to Prompt",
			lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth).Render(strings.Join(placeholders, ", ")),
			subjPrefix,
			m.massSubjectInput.View(),
			bodyPrefix,
			m.massBodyInput.View(),
			previewBlock,
			errBanner,
		))
	case screenMassReview:
		const perPage = 5
		selectedCount := len(m.selectedMassItems())
		headerInfo := lipgloss.NewStyle().Width(contentWidth).Render(fmt.Sprintf(
			"Recipients: %d · Selected: %d · Skipped (invalid/dup): %d · Delay: 1m–2m random",
			len(m.massItems),
			selectedCount,
			m.massSkippedCount,
		))
		if m.massSending {
			logsView := "(initializing mass campaign dispatch...)"
			if len(m.massLogs) > 0 {
				recent := m.massLogs
				if len(recent) > 8 {
					recent = recent[len(recent)-8:]
				}
				var wrapped []string
				logStyle := lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth)
				for _, l := range recent {
					wrapped = append(wrapped, logStyle.Render(l))
				}
				logsView = strings.Join(wrapped, "\n")
			}
			progressInfo := lipgloss.NewStyle().Foreground(amberText).Width(contentWidth).Render(
				fmt.Sprintf("Sending %d email(s) sequentially with a random 1–2 minute interval between emails...\n\n%s",
					len(m.massSendBatch),
					m.statusMsg,
				),
			)
			body = panel.Render(fmt.Sprintf(
				"Mass Email Step 5/5 · Sending Progress\n\n%s\n\n%s\n\n%s\n\n[Esc] Abort Campaign",
				headerInfo,
				progressInfo,
				logsView,
			))
		} else if m.massSendDone {
			resultStyle := lipgloss.NewStyle().Foreground(greenText).Width(contentWidth)
			resultText := m.statusMsg
			if m.massSendErr != "" {
				resultStyle = lipgloss.NewStyle().Foreground(marsRed).Width(contentWidth)
				resultText = "Completed with error: " + m.massSendErr
			}
			logsView := ""
			if len(m.massLogs) > 0 {
				recent := m.massLogs
				if len(recent) > 8 {
					recent = recent[len(recent)-8:]
				}
				var wrapped []string
				logStyle := lipgloss.NewStyle().Foreground(mutedText).Width(contentWidth)
				for _, l := range recent {
					wrapped = append(wrapped, logStyle.Render(l))
				}
				logsView = "\n\n" + strings.Join(wrapped, "\n")
			}
			body = panel.Render(fmt.Sprintf(
				"Mass Email Campaign Complete\n\n%s\n\n%s%s\n\n[Enter/Esc] Return to Dashboard",
				headerInfo,
				resultStyle.Render(resultText),
				logsView,
			))
		} else if m.massPreviewOpen && len(m.massItems) > 0 && m.massReviewCursor < len(m.massItems) {
			it := m.massItems[m.massReviewCursor]
			previewStyle := lipgloss.NewStyle().Width(contentWidth)
			body = panel.Render(fmt.Sprintf(
				"Rendered Email Preview (CSV Row %d)\n\n%s\n%s\n\n%s\n\n[v / Esc / Enter] Close Preview",
				it.RowNumber,
				previewStyle.Render("To: "+it.Email),
				previewStyle.Render("Subject: "+it.Subject),
				previewStyle.Render(it.Body),
			))
		} else {
			totalPages := max(1, (len(m.massItems)+perPage-1)/perPage)
			pageIdx := m.massReviewPage
			if pageIdx >= totalPages {
				pageIdx = totalPages - 1
			}
			if pageIdx < 0 {
				pageIdx = 0
			}
			start := pageIdx * perPage
			end := min(len(m.massItems), start+perPage)
			rowStyle := lipgloss.NewStyle().Width(contentWidth)
			var msgRows []string
			for i := start; i < end; i++ {
				it := m.massItems[i]
				cursor := "  "
				if i == m.massReviewCursor {
					cursor = "> "
				}
				check := "[ ]"
				if m.massSelected[it.RowNumber] {
					check = "[x]"
				}
				emailClean := cleanAndClip(it.Email, max(24, contentWidth-18))
				subjClean := cleanAndClip(it.Subject, max(30, contentWidth-18))
				bodyClip := cleanAndClip(it.Body, max(36, contentWidth-18))
				entry := fmt.Sprintf("%s%s Row %d · To: %s\n         Subject: %s\n         Preview: %s", cursor, check, it.RowNumber, emailClean, subjClean, bodyClip)
				msgRows = append(msgRows, rowStyle.Render(entry))
			}
			if len(msgRows) == 0 {
				msgRows = append(msgRows, "No valid recipient rows.")
			}
			pageLine := fmt.Sprintf("Page %d/%d · Showing %d-%d of %d (5 per page)", pageIdx+1, totalPages, start+1, end, len(m.massItems))
			if len(m.massItems) == 0 {
				pageLine = "Page 1/1 · 0 recipients"
			}
			body = panel.Render(fmt.Sprintf(
				"Mass Email Step 5/5 · Review Rendered Emails & Press [Enter] to Send\n\n%s\n%s\n\n%s\n\n[↑/↓] Move  [Space] Toggle  [a] All/None  [v] Full Preview  [←/→ or p/n] Page  [e] Edit Template  [Enter] Start Sending  [Esc] Back",
				headerInfo,
				lipgloss.NewStyle().Foreground(mutedText).Render(pageLine),
				strings.Join(msgRows, "\n\n"),
			))
		}
	}

	bar := statusBar.Width(m.width).Render(fmt.Sprintf(
		"%s  %s  UID:%d  %s",
		m.progressBar.ViewAs(m.lastEvent.Percent/100.0),
		strings.ToUpper(string(m.cfg.Incoming.Protocol)),
		m.lastUID,
		m.statusMsg,
	))

	return header + "\n\n" + body + "\n\n" + bar
}

func startOAuthSessionCmd() tea.Cmd {
	return func() tea.Msg {
		sess, err := auth.StartOpenRouterPKCE(context.Background())
		return oauthStartedMsg{sess: sess, err: err}
	}
}

func waitForOAuthCmd(sess *auth.PKCESession) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		key, err := sess.WaitAndExchange(ctx)
		return oauthCompleteMsg{apiKey: key, err: err}
	}
}

func openBrowserSilent(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	}
	if cmd != nil {
		_ = cmd.Start()
	}
}

func loadModelsCmd(apiKey string) tea.Cmd {
	return func() tea.Msg {
		c := openrouter.NewClient(apiKey)
		mods, err := c.ListModels(context.Background())
		if err != nil || len(mods) == 0 {
			mods = []openrouter.Model{
				{ID: "anthropic/claude-3.5-sonnet", Name: "Claude 3.5 Sonnet", ContextLength: 200000},
				{ID: "openai/gpt-4o-mini", Name: "GPT-4o Mini", ContextLength: 128000},
				{ID: "google/gemini-2.5-flash", Name: "Gemini 2.5 Flash", ContextLength: 1000000},
				{ID: "meta-llama/llama-3.3-70b-instruct", Name: "Llama 3.3 70B", ContextLength: 131072},
			}
		}
		return modelsLoadedMsg{models: mods}
	}
}

func generateMARCCmd(cfg config.Config, prompt string) tea.Cmd {
	return func() tea.Msg {
		c := openrouter.NewClient(cfg.OpenRouterAPIKey)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		p, err := c.GenerateMARC(ctx, cfg.SelectedModel, prompt)
		return marcGeneratedMsg{proposed: p, err: err}
	}
}

func waitForSyncProgress(ch <-chan mail.ProgressEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		return syncTickMsg{ev: ev, open: ok}
	}
}

func waitForSendProgress(ch <-chan mail.ProgressEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		return sendTickMsg{ev: ev, open: ok}
	}
}

func generateMassEmailCmd(cfg config.Config, prompt string, selectedCols []string, sampleRow map[string]string) tea.Cmd {
	return func() tea.Msg {
		c := openrouter.NewClient(cfg.OpenRouterAPIKey)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		tmpl, err := c.GenerateMassEmail(ctx, cfg.SelectedModel, prompt, selectedCols, sampleRow)
		return massGeneratedMsg{tmpl: tmpl, err: err}
	}
}

func waitForMassProgress(ch <-chan mail.ProgressEvent) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		return massTickMsg{ev: ev, open: ok}
	}
}

func (m *model) openMassCSVWorkflow() {
	m.massCSV = nil
	m.massErr = ""
	m.massGenerating = false
	m.massPreviewOpen = false
	m.massSending = false
	m.massSendDone = false
	m.massSendErr = ""
	m.massLogs = nil
	if m.massDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			m.massDir = cwd
		} else if home, err := os.UserHomeDir(); err == nil {
			m.massDir = home
		} else {
			m.massDir = "."
		}
	}
	m.loadMassDir()
	m.activeScreen = screenMassPickCSV
	m.statusMsg = "Select a CSV file on disk ([Enter] open/pick, [f] toggle all/CSV)"
}

func (m *model) loadMassDir() {
	entries, err := os.ReadDir(m.massDir)
	if err != nil {
		m.massEntries = nil
		m.massFileCursor = 0
		m.massFileScroll = 0
		m.massErr = err.Error()
		return
	}
	m.massErr = ""
	var dirs []massFileEntry
	var files []massFileEntry
	for _, de := range entries {
		name := de.Name()
		if !m.massShowAll && strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := filepath.Join(m.massDir, name)
		isDir := de.IsDir()
		if !isDir && de.Type()&os.ModeSymlink != 0 {
			if info, statErr := os.Stat(fullPath); statErr == nil {
				isDir = info.IsDir()
			}
		}
		if isDir {
			dirs = append(dirs, massFileEntry{name: name, path: fullPath, isDir: true})
			continue
		}
		if !m.massShowAll && !strings.EqualFold(filepath.Ext(name), ".csv") {
			continue
		}
		var sz int64
		if info, infoErr := de.Info(); infoErr == nil {
			sz = info.Size()
		}
		files = append(files, massFileEntry{name: name, path: fullPath, isDir: false, size: sz})
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].name) < strings.ToLower(dirs[j].name)
	})
	sort.Slice(files, func(i, j int) bool {
		return strings.ToLower(files[i].name) < strings.ToLower(files[j].name)
	})
	var list []massFileEntry
	parent := filepath.Dir(m.massDir)
	if parent != m.massDir {
		list = append(list, massFileEntry{name: "..", path: parent, isDir: true})
	}
	list = append(list, dirs...)
	list = append(list, files...)
	m.massEntries = list
	m.massFileCursor = 0
	m.massFileScroll = 0
}

func (m *model) selectedMassColumns() []string {
	if m.massCSV == nil {
		return nil
	}
	var out []string
	for i, h := range m.massCSV.Headers {
		if i == m.massEmailCol || m.massColSelected[i] {
			out = append(out, h)
		}
	}
	return out
}

func (m *model) setMassTemplateFocus(next int) tea.Cmd {
	m.massTmplFocus = ((next % 2) + 2) % 2
	m.massSubjectInput.Blur()
	m.massBodyInput.Blur()
	if m.massTmplFocus == 0 {
		return m.massSubjectInput.Focus()
	}
	return m.massBodyInput.Focus()
}

func (m *model) updateFocusedMassTemplateInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	if m.massTmplFocus == 0 {
		m.massSubjectInput, cmd = m.massSubjectInput.Update(msg)
	} else {
		m.massBodyInput, cmd = m.massBodyInput.Update(msg)
	}
	return cmd
}

func (m *model) selectedMassItems() []mass.MassItem {
	var out []mass.MassItem
	for _, it := range m.massItems {
		if m.massSelected[it.RowNumber] {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) startSendMass(items []mass.MassItem) tea.Cmd {
	batch := make([]mass.MassItem, len(items))
	copy(batch, items)
	m.massSendBatch = batch
	m.massSending = true
	m.massSendDone = false
	m.massSendErr = ""
	m.massLogs = nil
	m.lastEvent = mail.ProgressEvent{}
	ch := make(chan mail.ProgressEvent, 256)
	m.syncCh = ch
	dbg := m.debugMode
	smtpCfg := m.cfg.SMTP
	stRef := m.store
	csvPath := ""
	if m.massCSV != nil {
		csvPath = m.massCSV.FilePath
	}
	timeout := max(30*time.Minute, time.Duration(len(batch)+1)*3*time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	m.massSendCancel = cancel
	m.statusMsg = fmt.Sprintf("Starting sequential mass campaign for %d email(s) (1–2m random delay)...", len(batch))
	go func() {
		defer cancel()
		defer close(ch)
		_ = mass.SendCampaign(ctx, smtpCfg, stRef, csvPath, batch, ch, mass.MassSendOptions{
			Debug:    dbg,
			MinDelay: mass.MinMassDelay,
			MaxDelay: mass.MaxMassDelay,
			LogFunc: func(line string) {
				if dbg {
					appendDebugLog(line)
				}
			},
		})
	}()
	return waitForMassProgress(ch)
}

func (m *model) appendMassLog(line string) {
	if line == "" {
		return
	}
	if len(m.massLogs) > 0 && m.massLogs[len(m.massLogs)-1] == line {
		return
	}
	m.massLogs = append(m.massLogs, line)
	if len(m.massLogs) > 200 {
		m.massLogs = m.massLogs[len(m.massLogs)-200:]
	}
}

func formatFileSize(sz int64) string {
	if sz < 1024 {
		return fmt.Sprintf("%d B", sz)
	}
	if sz < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(sz)/1024.0)
	}
	return fmt.Sprintf("%.1f MB", float64(sz)/(1024.0*1024.0))
}

func cleanAndClip(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(s), " ")
	if clean == "" {
		return "(none)"
	}
	if maxRunes > 3 {
		runes := []rune(clean)
		if len(runes) > maxRunes {
			return string(runes[:maxRunes-3]) + "..."
		}
	}
	return clean
}

func appendDebugLog(line string) {
	dir, err := config.MarsHomeDir()
	if err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "debug.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}

func parseKeywordsCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	var out []string
	for _, p := range parts {
		kw := strings.TrimSpace(p)
		if kw == "" {
			continue
		}
		lower := strings.ToLower(kw)
		if _, exists := seen[lower]; exists {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, kw)
	}
	return out
}

func Run(cfg config.Config, st *store.Store, debug bool) error {
	p := tea.NewProgram(NewModel(cfg, st, debug), tea.WithAltScreen())
	_, err := p.Run()
	return err
}
