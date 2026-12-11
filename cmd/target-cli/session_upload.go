package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	target "github.com/daslicious/target-go"
	"golang.org/x/crypto/bcrypt"
)

const maxSessionUploadBytes = 1 << 20

type sessionUploadPayload struct {
	Account   string            `json:"account"`
	Cookies   map[string]string `json:"cookies"`
	UserAgent string            `json:"user_agent,omitempty"`
	Verify    *bool             `json:"verify,omitempty"`
}

func (a *app) registerSessionUpload(mux *http.ServeMux, acc *accounts) {
	hash := strings.TrimSpace(os.Getenv("PASSWORD_HASH"))
	if hash == "" {
		return
	}
	hashBytes := []byte(hash)
	mux.HandleFunc("POST /session", func(w http.ResponseWriter, r *http.Request) {
		if !validBearerBcrypt(r.Header.Get("Authorization"), hashBytes) {
			writeSessionJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		a.handleTargetSessionUpload(w, r, acc)
	})
	mux.HandleFunc("GET /session/status", func(w http.ResponseWriter, r *http.Request) {
		if !validBearerBcrypt(r.Header.Get("Authorization"), hashBytes) {
			writeSessionJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		names, _, err := acc.discover()
		if err != nil {
			writeSessionJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		accounts := make([]map[string]string, 0, len(names))
		for _, name := range names {
			accounts = append(accounts, map[string]string{"account": name})
		}
		writeSessionJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
	})
}

func validBearerBcrypt(header string, hashBytes []byte) bool {
	scheme, token, found := strings.Cut(strings.TrimSpace(header), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword(hashBytes, []byte(strings.TrimSpace(token))) == nil
}

func (a *app) handleTargetSessionUpload(w http.ResponseWriter, r *http.Request, acc *accounts) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSessionUploadBytes+1))
	if err != nil {
		writeSessionJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}
	if len(raw) > maxSessionUploadBytes {
		writeSessionJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
		return
	}

	var payload sessionUploadPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeSessionJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid JSON: %v", err)})
		return
	}

	account := strings.TrimSpace(payload.Account)
	if account == "" {
		account = "default"
	}
	path, err := target.SessionPath(a.sessionDir, account)
	if err != nil {
		writeSessionJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(payload.Cookies) == 0 {
		writeSessionJSON(w, http.StatusBadRequest, map[string]string{"error": "cookies map is empty"})
		return
	}

	session := &target.Session{
		Cookie:  formatCookieHeader(payload.Cookies),
		Headers: map[string]string{},
		SavedAt: time.Now().UTC(),
	}
	if ua := strings.TrimSpace(payload.UserAgent); ua != "" {
		session.Headers["user-agent"] = ua
	}

	shouldVerify := payload.Verify == nil || *payload.Verify
	if shouldVerify {
		client := target.NewClient(session, a.opts...)
		if _, err := client.OrderHistory(r.Context(), target.PurchaseOnline, 1, 1); err != nil {
			writeSessionJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": fmt.Sprintf("not saved, Target refused the session: %v", err),
			})
			return
		}
	}

	if err := target.SaveSession(path, session); err != nil {
		writeSessionJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	acc.mu.Lock()
	delete(acc.clients, account)
	acc.mu.Unlock()

	a.logger.Info("updated Target session via /session", "account", account, "cookie_count", len(payload.Cookies), "verified", shouldVerify)
	writeSessionJSON(w, http.StatusOK, map[string]any{
		"account":      account,
		"cookie_count": len(payload.Cookies),
		"verified":     shouldVerify,
	})
}

func formatCookieHeader(cookies map[string]string) string {
	names := make([]string, 0, len(cookies))
	for k := range cookies {
		if strings.TrimSpace(k) != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	pairs := make([]string, 0, len(names))
	for _, k := range names {
		pairs = append(pairs, fmt.Sprintf("%s=%s", k, cookies[k]))
	}
	return strings.Join(pairs, "; ")
}

func writeSessionJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal marshal error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
