package bridge

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBearerAuth(t *testing.T) {
	tests := []struct {
		name, authorization, wantChallenge, mustNotLog string
		wantStatus                                     int
	}{
		{"missing", "", `Bearer realm="mt"`, "", 401},
		{"no scheme", "secret", `Bearer realm="mt"`, "", 401},
		{"other scheme", "Basic secret", `Bearer realm="mt"`, "", 401},
		{"wrong", "Bearer wrong-secret", `Bearer realm="mt", error="invalid_token"`, "wrong-secret", 401},
		{"prefix of token", "Bearer secre", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"longer than token", "Bearer secretx", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"trailing space", "Bearer secret ", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"lowercase scheme", "bearer secret", "", "", 200},
		{"extra spaces", "Bearer   secret", "", "", 200},
		{"correct", "Bearer secret", "", "", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			called := false
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusOK) })
			h := bearerAuth("test", "secret", slog.New(slog.NewTextHandler(&logs, nil)), next)
			req := httptest.NewRequest(http.MethodPost, EndpointPath, nil)
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != tt.wantChallenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tt.wantChallenge)
			}
			if called != (tt.wantStatus == http.StatusOK) {
				t.Errorf("next handler called = %v", called)
			}
			if tt.mustNotLog != "" && strings.Contains(logs.String(), tt.mustNotLog) {
				t.Errorf("log contains the presented token: %s", logs.String())
			}
			if tt.wantStatus == http.StatusUnauthorized && logs.Len() == 0 {
				t.Error("an auth failure must be logged")
			}
		})
	}
}

// TestBearerAuth_LogsTheBridgeName pins that an auth failure names the
// bridge it was answered for: one process serves several bridges, and the
// client address alone cannot tell which of them was probed.
func TestBearerAuth_LogsTheBridgeName(t *testing.T) {
	for _, authorization := range []string{"", "Bearer wrong-secret"} {
		var logs bytes.Buffer
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
		h := bearerAuth("everything", "secret", slog.New(slog.NewTextHandler(&logs, nil)), next)
		req := httptest.NewRequest(http.MethodPost, EndpointPath, nil)
		req.Header.Set("Authorization", authorization)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status = %d, want 401", authorization, rec.Code)
		}
		if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "bridge=everything") {
			t.Errorf("Authorization %q: log = %q, want a WARN naming bridge=everything", authorization, got)
		}
	}
}
