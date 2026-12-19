package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
)

func TestLobbyWorkflowConsumesPromptsAndOwnsActions(t *testing.T) {
	var workflow lobbyWorkflow
	request := lobbyRequest{Event: "open", Capacity: "available"}
	for _, code := range []string{"R1", "R2", "R3", "R4", "R5"} {
		request.Rooms = append(request.Rooms, lobbyRoom{Code: code, Title: "Room", Players: 1, MaxPlayers: 10})
	}
	first, ok := workflow.step(request, true)
	if !ok || first.Action != "prompt" || !strings.Contains(first.Text, "创建") || strings.Contains(first.Text, "R5") {
		t.Fatalf("unexpected first page %+v", first)
	}
	request.Event, request.Prompt, request.Input = "input", first.Prompt, "list"
	second, ok := workflow.step(request, true)
	if !ok || second.Prompt == first.Prompt || !strings.Contains(second.Text, "R5") {
		t.Fatalf("unexpected second page %+v", second)
	}
	request.Input = "new"
	if _, ok := workflow.step(request, true); ok {
		t.Fatal("accepted a reply to an obsolete prompt")
	}
	request.Prompt = second.Prompt
	creation, ok := workflow.step(request, true)
	if !ok || creation.Action != "create" || creation.Text == "" {
		t.Fatalf("unexpected creation action %+v", creation)
	}
	if _, ok := workflow.step(request, true); ok {
		t.Fatal("accepted a duplicate creation")
	}
	request.Event, request.Prompt, request.Input = "goto", 0, " A0412 "
	join, ok := workflow.step(request, false)
	if !ok || join.Action != "join" || join.Code != "A0412" {
		t.Fatalf("unexpected private code action %+v", join)
	}
}

func TestHostedPublishRequiresCurrentAdmittedCreator(t *testing.T) {
	prior := global.Config
	t.Cleanup(func() { global.Config = prior })
	global.Config = bean.NewCoreConfig()
	global.Config.CascadeLobby = true
	global.Config.CascadeHostedCreatorID = "host"
	ips, err := ParseIPAllowList([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{cfg: Config{TrustMode: TrustIP, TrustedIPs: ips}, registry: NewRegistry(time.Minute)}
	for _, player := range []string{"host", "guest"} {
		session := g.registry.Register(player, nil)
		t.Cleanup(session.close)
		session.forwardingPeer = "127.0.0.1"
		session.forwarded = forwardedState{Method: "local", ExpiresAt: time.Now().Add(time.Minute)}
		if err := session.bind(player, "token-"+player); err != nil {
			t.Fatal(err)
		}
	}
	send := func(player, event, input string, status int, action string) {
		t.Helper()
		payload, err := json.Marshal(lobbyRequest{Event: event, Input: input, Capacity: "unsupported"})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+player+"/lobby-step", bytes.NewReader(payload))
		req.RemoteAddr = "127.0.0.1:1234"
		response := httptest.NewRecorder()
		g.controlRouter().ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("publish step got status %d, want %d: %s", response.Code, status, response.Body.String())
		}
		var body lobbyResponse
		if action != "" && (json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Action != action) {
			t.Fatalf("got %q, want %q", body.Action, action)
		}
	}
	send("host", "open", "", http.StatusForbidden, "")
	send("host", "publish", "", http.StatusOK, "stay")
	g.registry.Get("host").RecordAdmission(time.Now())
	g.registry.Get("guest").RecordAdmission(time.Now())
	send("guest", "publish", "", http.StatusOK, "stay")
	send("host", "publish", "unrecognized argument", http.StatusOK, "stay")
	send("host", "publish", "", http.StatusOK, "publish")
}

func TestAdmittedRoomAvalonOwnsNavigationWithoutHostedWorkflow(t *testing.T) {
	prior := global.Config
	t.Cleanup(func() { global.Config = prior })
	global.Config = bean.NewCoreConfig()
	global.Config.CascadeLobby = false
	ips, err := ParseIPAllowList([]string{"127.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{cfg: Config{TrustMode: TrustIP, TrustedIPs: ips}, registry: NewRegistry(time.Minute)}
	s := g.registry.Register("session", nil)
	t.Cleanup(s.close)
	s.forwardingPeer = "127.0.0.1"
	s.forwarded = forwardedState{Method: "local", ExpiresAt: time.Now().Add(time.Minute)}
	if err := s.bind("player", "token"); err != nil {
		t.Fatal(err)
	}
	send := func(event, input string, want int) lobbyResponse {
		t.Helper()
		payload, err := json.Marshal(lobbyRequest{Event: event, Input: input, Capacity: "unsupported"})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/session/lobby-step", bytes.NewReader(payload))
		req.RemoteAddr = "127.0.0.1:1234"
		response := httptest.NewRecorder()
		g.controlRouter().ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s before/after admission got status %d, want %d: %s", event, response.Code, want, response.Body.String())
		}
		var body lobbyResponse
		if want == http.StatusOK && json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatal("invalid navigation response")
		}
		return body
	}
	send("goto", "A0412", http.StatusForbidden)
	send("publish", "", http.StatusForbidden)
	s.RecordAdmission(time.Now())
	if body := send("goto", " A0412 ", http.StatusOK); body.Action != "join" || body.Code != "A0412" {
		t.Fatalf("unexpected navigation action %+v", body)
	}
	if body := send("open", "unexpected", http.StatusOK); body.Action != "stay" || body.Text != "Usage: /rooms" {
		t.Fatalf("unexpected malformed navigation result %+v", body)
	}
	send("publish", "", http.StatusForbidden)
}
