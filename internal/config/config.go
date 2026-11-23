package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

type IncomingProtocol string

const (
	ProtocolIMAP IncomingProtocol = "imap"
	ProtocolPOP3 IncomingProtocol = "pop3"
)

type MailServerConfig struct {
	Protocol     IncomingProtocol `json:"protocol"`
	Host         string           `json:"host"`
	Port         int              `json:"port"`
	UseTLS       bool             `json:"use_tls"`
	Username     string           `json:"username"`
	Password     string           `json:"password"`
	Mailbox      string           `json:"mailbox"`
	PollInterval int              `json:"poll_interval_seconds"`
}

type SMTPConfig struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	UseTLS    bool   `json:"use_tls"`
	FromName  string `json:"from_name"`
	FromEmail string `json:"from_email"`
	Username  string `json:"username"`
	Password  string `json:"password"`
}

type RetryPolicy struct {
	MaxRetries       int           `json:"max_retries"`
	InitialBackoffMs int           `json:"initial_backoff_ms"`
	MaxBackoffMs     int           `json:"max_backoff_ms"`
	Multiplier       float64       `json:"multiplier"`
	Timeout          time.Duration `json:"timeout"`
}

type Config struct {
	OpenRouterAPIKey string           `json:"openrouter_api_key"`
	AuthMethod       string           `json:"auth_method"` // oauth2 | api_key
	SelectedModel    string           `json:"selected_model"`
	Incoming         MailServerConfig `json:"incoming"`
	SMTP             SMTPConfig       `json:"smtp"`
	Retry            RetryPolicy      `json:"retry"`
}

func MarsHomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".mars")
	if err := os.MkdirAll(filepath.Join(dir, "marcs"), 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func DefaultConfig() Config {
	return Config{
		SelectedModel: "anthropic/claude-3.5-sonnet",
		Incoming: MailServerConfig{
			Protocol:     ProtocolIMAP,
			Host:         "imap.gmail.com",
			Port:         993,
			UseTLS:       true,
			Mailbox:      "INBOX",
			PollInterval: 60,
		},
		SMTP: SMTPConfig{
			Host:     "smtp.gmail.com",
			Port:     587,
			UseTLS:   true,
			FromName: "MARS Auto-Reply",
		},
		Retry: RetryPolicy{
			MaxRetries:       4,
			InitialBackoffMs: 1000,
			MaxBackoffMs:     30000,
			Multiplier:       2.0,
			Timeout:          20 * time.Second,
		},
	}
}

func Load() (Config, error) {
	dir, err := MarsHomeDir()
	if err != nil {
		return DefaultConfig(), err
	}
	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg := DefaultConfig()
		_ = Save(cfg)
		return cfg, nil
	}
	if err != nil {
		return DefaultConfig(), err
	}
	cfg := DefaultConfig()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return DefaultConfig(), err
	}
	return cfg, nil
}

func Save(cfg Config) error {
	dir, err := MarsHomeDir()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600)
}
