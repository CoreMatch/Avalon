package standalonesignin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaimCannotLinkExistingAccountWithoutItsPassword(t *testing.T) {
	const id = "123456789abc123456789abc12345678"
	const other = "987654321abc123456789abc12345678"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_, _ = io.WriteString(w, `{"access_token":"service","expires_in":300}`)
		case "/internal/claim-user":
			_, _ = io.WriteString(w, `{"success":true,"data":{"uuid":"`+id+`","created":false}}`)
		case "/internal/verify-credentials":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["password"] {
			case "right-pass":
				_, _ = io.WriteString(w, `{"UUID":"`+id+`"}`)
			case "other-pass":
				_, _ = io.WriteString(w, `{"UUID":"`+other+`"}`)
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/internal/rw/account-status":
			_, _ = io.WriteString(w, `{"success":true,"data":{"active":true}}`)
		}
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	newService := func() *Service {
		t.Helper()
		s, err := New(server.URL, "avalon", "fixture-secret", dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := context.Background()
	original := newService()
	if _, err := original.SignIn(ctx, "game-id", "127.0.0.1", "Pilot", "test@example.invalid", "wrong-password", true); err != ErrRefused {
		t.Fatalf("incorrect claim password returned %v", err)
	}
	if prior, err := readLink(original.bindingPath("game-id")); prior != "" || err != nil {
		t.Fatal("refused claim persisted a link")
	}
	if claimed, err := newService().SignIn(ctx, "game-id", "127.0.0.1", "Pilot", "test@example.invalid", "right-pass", true); err != nil || claimed != id {
		t.Fatalf("valid claim failed: %v", err)
	}
	if _, err := newService().SignIn(ctx, "game-id", "127.0.0.1", "Pilot", "other", "other-pass", false); err != ErrRefused {
		t.Fatalf("immutable binding allowed another Core account: %v", err)
	}
}
