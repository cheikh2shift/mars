package marc

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mars-mail/mars/internal/config"
	"gopkg.in/yaml.v3"
)

type MARC struct {
	Version            int       `yaml:"version" json:"version"`
	Name               string    `yaml:"name" json:"name"`
	Slug               string    `yaml:"slug" json:"slug"`
	Enabled            bool      `yaml:"enabled" json:"enabled"`
	MatchMode          string    `yaml:"match_mode" json:"match_mode"`
	Keywords           []string  `yaml:"keywords" json:"keywords"`
	ExcludeKeywords    []string  `yaml:"exclude_keywords,omitempty" json:"exclude_keywords"`
	ReplySubjectPrefix string    `yaml:"reply_subject_prefix" json:"reply_subject_prefix"`
	ReplySubject       string    `yaml:"reply_subject,omitempty" json:"reply_subject,omitempty"`
	AutoReplyMessage   string    `yaml:"auto_reply_message" json:"auto_reply_message"`
	CooldownHours      int       `yaml:"cooldown_hours" json:"cooldown_hours"`
	CreatedAt          time.Time `yaml:"created_at" json:"created_at"`
}

var nonSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

func Slugify(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = nonSlugChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "marc-rule"
	}
	return s
}

func WriteFile(m *MARC) (string, error) {
	dir, err := config.MarsHomeDir()
	if err != nil {
		return "", err
	}
	if m.Version == 0 {
		m.Version = 1
	}
	if m.Slug == "" {
		m.Slug = Slugify(m.Name)
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	if m.ReplySubjectPrefix == "" && strings.TrimSpace(m.ReplySubject) == "" {
		m.ReplySubjectPrefix = "RE: "
	}
	path := filepath.Join(dir, "marcs", m.Slug+".marc")
	data, err := yaml.Marshal(m)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func ReadFile(path string) (*MARC, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m MARC
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

var (
	mimeHeaderLineRe = regexp.MustCompile(`(?im)^(?:content-(?:type|transfer-encoding|disposition|id)|mime-version)\s*:.*$`)
	mimeBoundaryRe   = regexp.MustCompile(`(?m)^--[A-Za-z0-9'()+_,\-./:=? ]{6,}--?\s*$`)
	htmlTagRe        = regexp.MustCompile(`<[^>]+>`)
)

func cleanSearchableText(subject, body string) string {
	cleanedBody := mimeHeaderLineRe.ReplaceAllString(body, " ")
	cleanedBody = mimeBoundaryRe.ReplaceAllString(cleanedBody, " ")
	cleanedBody = htmlTagRe.ReplaceAllString(cleanedBody, " ")
	return strings.ToLower(subject + "\n" + cleanedBody)
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func keywordMatches(haystack, kw string) bool {
	kw = strings.TrimSpace(strings.ToLower(kw))
	if kw == "" {
		return false
	}
	pattern := regexp.QuoteMeta(kw)
	if isWordByte(kw[0]) {
		pattern = `(?:^|[^a-z0-9_])` + pattern
	}
	if isWordByte(kw[len(kw)-1]) {
		pattern = pattern + `(?:$|[^a-z0-9_])`
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return strings.Contains(haystack, kw)
	}
	return re.MatchString(haystack)
}

func normalizeKeywords(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, kw := range raw {
		trimmed := strings.TrimSpace(kw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (m *MARC) EffectiveMatchMode() string {
	mode := strings.ToLower(strings.TrimSpace(m.MatchMode))
	if mode == "any" {
		return "any"
	}
	return "all"
}

func (m *MARC) Evaluate(subject, body string) (matched bool, matchedKWs []string, missingKWs []string, excludedBy string) {
	keywords := normalizeKeywords(m.Keywords)
	if !m.Enabled || len(keywords) == 0 {
		return false, nil, keywords, ""
	}
	haystack := cleanSearchableText(subject, body)
	for _, ex := range m.ExcludeKeywords {
		if ex != "" && keywordMatches(haystack, ex) {
			return false, nil, keywords, ex
		}
	}
	for _, kw := range keywords {
		if keywordMatches(haystack, kw) {
			matchedKWs = append(matchedKWs, kw)
		} else {
			missingKWs = append(missingKWs, kw)
		}
	}
	if m.EffectiveMatchMode() == "any" {
		return len(matchedKWs) > 0, matchedKWs, missingKWs, ""
	}
	return len(missingKWs) == 0 && len(matchedKWs) > 0, matchedKWs, missingKWs, ""
}

func (m *MARC) EffectiveReplySubjectPrefix() string {
	if m.ReplySubjectPrefix == "" {
		return "RE: "
	}
	return m.ReplySubjectPrefix
}

func (m *MARC) FormatReplySubject(incomingSubject string) string {
	if strings.TrimSpace(m.ReplySubject) != "" {
		if strings.Contains(m.ReplySubject, "{subject}") {
			return strings.ReplaceAll(m.ReplySubject, "{subject}", incomingSubject)
		}
		return m.ReplySubject
	}
	prefix := m.EffectiveReplySubjectPrefix()
	if strings.Contains(prefix, "{subject}") {
		return strings.ReplaceAll(prefix, "{subject}", incomingSubject)
	}
	trimmed := strings.TrimSpace(incomingSubject)
	if strings.EqualFold(prefix, "RE: ") && len(trimmed) >= 3 && strings.EqualFold(trimmed[:3], "re:") {
		rest := strings.TrimSpace(trimmed[3:])
		return prefix + rest
	}
	return prefix + incomingSubject
}

func (m *MARC) Matches(subject, body string) bool {
	matched, _, _, _ := m.Evaluate(subject, body)
	return matched
}
