package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

type PKCESession struct {
	CodeVerifier  string
	CodeChallenge string
	CallbackURL   string
	AuthURL       string
	listener      net.Listener
	srv           *http.Server
	codeCh        chan string
	errCh         chan error
}

func StartOpenRouterPKCE(ctx context.Context) (*PKCESession, error) {
	verifierBytes := make([]byte, 32)
	if _, err := rand.Read(verifierBytes); err != nil {
		return nil, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	port := ln.Addr().(*net.TCPAddr).Port
	callbackURL := fmt.Sprintf("http://localhost:%d/callback", port)
	authURL := fmt.Sprintf(
		"https://openrouter.ai/auth?callback_url=%s&code_challenge=%s&code_challenge_method=S256",
		url.QueryEscape(callbackURL),
		url.QueryEscape(challenge),
	)

	sess := &PKCESession{
		CodeVerifier:  verifier,
		CodeChallenge: challenge,
		CallbackURL:   callbackURL,
		AuthURL:       authURL,
		listener:      ln,
		codeCh:        make(chan string, 1),
		errCh:         make(chan error, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "Missing authorization code", http.StatusBadRequest)
			sess.errCh <- errors.New("missing authorization code in callback")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, "<h2>MARS connected to OpenRouter</h2><p>You may close this tab and return to your terminal.</p>")
		sess.codeCh <- code
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	sess.srv = srv
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			sess.errCh <- serveErr
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()

	return sess, nil
}

func (s *PKCESession) WaitAndExchange(ctx context.Context) (string, error) {
	defer func() {
		if s.srv != nil {
			_ = s.srv.Close()
		}
		_ = s.listener.Close()
	}()

	var code string
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-s.errCh:
		return "", err
	case code = <-s.codeCh:
	}

	payload := map[string]string{
		"code":                  code,
		"code_verifier":         s.CodeVerifier,
		"code_challenge_method": "S256",
	}
	body, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://openrouter.ai/api/v1/auth/keys", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("openrouter key exchange failed: status %d", resp.StatusCode)
	}

	var result struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.Key == "" {
		return "", errors.New("empty API key returned from OpenRouter")
	}
	return result.Key, nil
}
