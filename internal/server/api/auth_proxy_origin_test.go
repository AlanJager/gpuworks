package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// A TLS reverse proxy preserves the browser's Origin and Fetch Metadata but
// addresses the upstream by its private HTTP authority (Nginx's default Host).
func TestTrustedProxyConsoleLoginAndPasswordChange(t *testing.T) {
	const external = "https://console.example:18800"
	for _, mode := range []string{"same-origin metadata", "configured origin"} {
		t.Run(mode, func(t *testing.T) {
			st, signer, _ := newSessionRouter(t)
			policy := auth.SessionPolicy{Proxies: listedProxies("192.0.2.20")}
			if mode == "configured origin" {
				policy.TrustedOrigins = []string{external}
			}
			router := Router(Deps{Store: st, AuthSigner: signer}, policy)
			post := func(path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "http://192.0.2.107:8800/api/v1/auth/"+path, strings.NewReader(body))
				req.RemoteAddr = "192.0.2.20:51515"
				req.Header.Set("Origin", external)
				if mode == "same-origin metadata" {
					req.Header.Set("Sec-Fetch-Site", "same-origin")
				}
				if cookie != nil {
					req.AddCookie(cookie)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}
			login := func(password string, want int) *httptest.ResponseRecorder {
				rec := post("login", `{"username":"admin","password":"`+password+`"}`, nil)
				if rec.Code != want {
					t.Fatalf("login status = %d, want %d", rec.Code, want)
				}
				return rec
			}
			login("incorrect-password", http.StatusUnauthorized)
			cookies := login(testPassword, http.StatusOK).Result().Cookies()
			if len(cookies) != 1 || cookies[0].Name != managementCookie || !cookies[0].Secure {
				t.Fatal("expected a Secure management session")
			}
			const next = "GPUWorks@2026"
			if rec := post("password", passwordBody("incorrect-password", next), cookies[0]); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), ErrorCurrentPasswordInvalid) {
				t.Fatalf("wrong current password status = %d", rec.Code)
			}
			rec := post("password", passwordBody(testPassword, next), cookies[0])
			if rec.Code != http.StatusOK {
				t.Fatalf("change password status = %d", rec.Code)
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == managementCookie && !c.Secure {
					t.Fatal("password change downgraded the session cookie")
				}
			}
			login(next, http.StatusOK)
		})
	}
}

func TestManagementOriginRejectionLogsOnlyOrigins(t *testing.T) {
	var logs bytes.Buffer
	router := Router(Deps{Log: slog.New(slog.NewJSONHandler(&logs, nil))})
	for _, origin := range []string{"https://console.example:18800", "https://alice:password@example.com/?token=secret"} {
		req := httptest.NewRequest(http.MethodPost, "http://backend:8800/api/v1/auth/login", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrorManagementOriginRejected) {
			t.Fatalf("wrong refusal: %d %s", rec.Code, rec.Body)
		}
	}
	got := logs.String()
	if !strings.Contains(got, `"browser_origin":"https://console.example:18800"`) || !strings.Contains(got, `"observed_origin":"http://backend:8800"`) || strings.Contains(got, "password") || strings.Contains(got, "secret") {
		t.Fatal("log did not contain just the two sanitized origins")
	}
}
