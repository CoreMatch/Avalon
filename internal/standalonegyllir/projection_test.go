package standalonegyllir

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProjectionRequiresScopedReaderAndTracksRoom(t *testing.T) {
	const resource = "https://avalon.test"
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func(status int, code string, data map[string]any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": status == 200, "code": code, "data": data,
				"meta": map[string]string{"request_id": "fixture"}})
		}
		if r.URL.Path == "/oauth/token" {
			if r.FormValue("scope") != "ops.token.verify" || r.FormValue("resource") != "" {
				t.Error("projection verifier token was requested under the wrong scope")
			}
			send(200, "", map[string]any{"access_token": "projection-verifier", "token_type": "Bearer", "expires_in": 60})
			return
		}
		var input map[string]string
		if r.URL.Path != "/internal/verify-token" || r.Header.Get("Authorization") != "Bearer projection-verifier" ||
			json.NewDecoder(r.Body).Decode(&input) != nil || input["resource"] != resource {
			t.Error("unexpected projection introspection request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch input["token"] {
		case "bad":
			send(401, "oauth_invalid_grant", nil)
		case "unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			send(200, "", map[string]any{"is_service": true, "client_id": input["token"],
				"resource": resource, "scopes": []string{"rw_lobby_read"}})
		}
	}))
	defer fixture.Close()
	config := Config{APIURL: fixture.URL, CoreURL: fixture.URL, Issuer: "gyllir", Lobby: "avalon",
		Deployment: "direct", ClientID: "challenge", Projection: ProjectionConfig{
			Listen: "127.0.0.1:5394", Resource: resource, ReaderClientID: "gyllir-reader",
			VerifierClientID: "avalon-verifier", BackendID: "local",
		}}
	admission := Admission{config: config}
	room := RoomObservation{Players: 1, Capacity: 8, Open: true, Generation: "lobby-instance"}
	server, err := admission.Projection("fixture", func() RoomObservation { return room })
	if err != nil {
		t.Fatal(err)
	}
	client, err := newAPI(config, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	client.scope, client.resource = "ops.token.verify", ""
	client.http = fixture.Client()
	p := projection{config: config, api: client, room: admission.room}
	for _, test := range []struct {
		token string
		code  int
	}{
		{"", 401}, {"bad", 403}, {"other-service", 403}, {"unavailable", 503}, {"gyllir-reader", 200},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/rw/lobby-projection", nil)
		if test.token != "" {
			request.Header.Set("Authorization", "Bearer "+test.token)
		}
		recorder := httptest.NewRecorder()
		p.serve(recorder, request)
		if recorder.Code != test.code {
			t.Fatalf("token %q returned %d: %s", test.token, recorder.Code, recorder.Body.String())
		}
		if test.code == http.StatusOK {
			var envelope struct{ Data projectionData }
			if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil ||
				envelope.Data.State != "open" || envelope.Data.Generation != room.Generation ||
				envelope.Data.Deployment != "direct" || envelope.Data.Backend != "local" ||
				envelope.Data.Lobby != "avalon" || envelope.Data.Ports == nil ||
				recorder.Header().Get("X-Armorial-RW-Issuer") != "gyllir" ||
				recorder.Header().Get("X-Armorial-RW-Verification-Version") != "2" {
				t.Fatalf("invalid verified projection: %s", recorder.Body.String())
			}
		}
	}
	room.Players = room.Capacity
	if admission.canJoin() {
		t.Fatal("a full room accepted an Enhanced challenge")
	}
	recorder := httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/elsewhere", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("projection listener exposed unknown path: %d", recorder.Code)
	}
}
