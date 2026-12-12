package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	target "github.com/daslicious/target-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func TestSessionUploadEndpoint(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("gateway-secret"), bcrypt.MinCost)
	require.NoError(t, err)
	t.Setenv("PASSWORD_HASH", string(hash))

	dir := t.TempDir()
	a := &app{
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		sessionDir: dir,
		account:    "default",
	}
	handler := a.newMCPHTTPHandler(a.newAccounts())

	t.Run("rejects_missing_auth", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(`{}`))
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("saves_session_with_valid_auth", func(t *testing.T) {
		body := `{"account":"alice","cookies":{"accessToken":"tok","refreshToken":"ref"},"user_agent":"Mozilla/5.0","verify":false}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var out map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		assert.Equal(t, "alice", out["account"])
		assert.Equal(t, float64(2), out["cookie_count"])

		_, statErr := os.Stat(filepath.Join(dir, "session-alice.json"))
		require.NoError(t, statErr)
	})

	t.Run("rejects_whitespace_only_cookie_names", func(t *testing.T) {
		body := `{"account":"alice","cookies":{"   ":"tok"},"verify":false}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		handler.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("evicts_cached_client_on_upload", func(t *testing.T) {
		acc := a.newAccounts()
		acc.clients["alice"] = target.NewClient(&target.Session{Cookie: "accessToken=stale"})
		h := a.newMCPHTTPHandler(acc)

		body := `{"account":"alice","cookies":{"accessToken":"fresh","refreshToken":"ref2"},"verify":false}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		h.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		acc.mu.Lock()
		_, stillCached := acc.clients["alice"]
		acc.mu.Unlock()
		assert.False(t, stillCached, "expected cached client to be evicted after session upload")
	})

	t.Run("preserves_existing_session_on_verification_failure", func(t *testing.T) {
		rejectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer rejectServer.Close()

		sessionPath := filepath.Join(dir, "session-alice.json")
		original, err := os.ReadFile(sessionPath)
		require.NoError(t, err)

		verifyApp := &app{
			logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
			sessionDir: dir,
			account:    "default",
			opts: []target.ClientOption{
				target.WithBaseURL(rejectServer.URL),
				target.WithHTTPClient(rejectServer.Client()),
			},
		}
		h := verifyApp.newMCPHTTPHandler(verifyApp.newAccounts())

		body := `{"account":"alice","cookies":{"accessToken":"bad","refreshToken":"bad"},"verify":true}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/session", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-secret")
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		after, err := os.ReadFile(sessionPath)
		require.NoError(t, err)
		assert.Equal(t, string(original), string(after))
	})
}
