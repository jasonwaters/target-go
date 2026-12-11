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
}
