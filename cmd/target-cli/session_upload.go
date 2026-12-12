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

type parsedUpload struct {
	account      string
	path         string
	session      *target.Session
	cookieCount  int
	shouldVerify bool
}

func parseSessionUploadRequest(r *http.Request, acc *accounts) (parsedUpload, int, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSessionUploadBytes+1))
	if err != nil {
		return parsedUpload{}, http.StatusBadRequest, fmt.Errorf("failed to read request body")
	}
	if len(raw) > maxSessionUploadBytes {
		return parsedUpload{}, http.StatusRequestEntityTooLarge, fmt.Errorf("request body too large")
	}

	var payload sessionUploadPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return parsedUpload{}, http.StatusBadRequest, fmt.Errorf("invalid JSON: %v", err)
	}

	account := strings.TrimSpace(payload.Account)
	if account == "" {
		account = "default"
	}
	path, err := acc.path(account)
	if err != nil {
		return parsedUpload{}, http.StatusBadRequest, err
	}
	cookieHeader, cookieCount := formatCookieHeader(payload.Cookies)
	if cookieCount == 0 {
		return parsedUpload{}, http.StatusBadRequest, fmt.Errorf("cookies map is empty")
	}

	session := &target.Session{
		Cookie:  cookieHeader,
		Headers: map[string]string{},
		SavedAt: time.Now().UTC(),
	}
	if ua := strings.TrimSpace(payload.UserAgent); ua != "" {
		session.Headers["user-agent"] = ua
	}

	return parsedUpload{
		account:      account,
		path:         path,
		session:      session,
		cookieCount:  cookieCount,
		shouldVerify: payload.Verify == nil || *payload.Verify,
	}, http.StatusOK, nil
}

func (a *app) handleTargetSessionUpload(w http.ResponseWriter, r *http.Request, acc *accounts) {
	req, statusCode, err := parseSessionUploadRequest(r, acc)
	if err != nil {
		writeSessionJSON(w, statusCode, map[string]string{"error": err.Error()})
		return
	}

	if req.shouldVerify {
		client := target.NewClient(req.session, a.opts...)
		if _, err := client.OrderHistory(r.Context(), target.PurchaseOnline, 1, 1); err != nil {
			writeSessionJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": fmt.Sprintf("not saved, Target refused the session: %v", err),
			})
			return
		}
	}

	acc.mu.Lock()
	saveErr := target.SaveSession(req.path, req.session)
	if saveErr == nil {
		delete(acc.clients, req.account)
	}
	acc.mu.Unlock()
	if saveErr != nil {
		writeSessionJSON(w, http.StatusInternalServerError, map[string]string{"error": saveErr.Error()})
		return
	}

	a.logger.Info("updated Target session via /session", "account", req.account, "cookie_count", req.cookieCount, "verified", req.shouldVerify)
	writeSessionJSON(w, http.StatusOK, map[string]any{
		"account":      req.account,
		"cookie_count": req.cookieCount,
		"verified":     req.shouldVerify,
	})
}

func formatCookieHeader(cookies map[string]string) (string, int) {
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
	return strings.Join(pairs, "; "), len(names)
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
