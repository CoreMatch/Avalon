package standalonegyllir

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDirectSocketProofAndStockCompatibility(t *testing.T) {
	var polls atomic.Int32
	var approved atomic.Bool
	var registered atomic.Pointer[proof]
	const profile = "12345678123456781234567812345678"
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(status int, data any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true, "data": data, "meta": map[string]string{"request_id": "fixture"},
			})
		}
		if r.URL.Path == "/oauth/token" {
			user, pass, _ := r.BasicAuth()
			if user != "avalon-enhanced" || pass != "fixture" ||
				r.FormValue("resource") != "https://"+r.Host ||
				r.FormValue("scope") != "rw_challenge_register rw_challenge_consume" {
				t.Error("incorrect credential request")
			}
			reply(200, map[string]any{"access_token": "server-token", "token_type": "Bearer", "expires_in": 60})
			return
		}
		if r.Header.Get("Authorization") != "Bearer server-token" {
			t.Error("challenge API needs the service token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var input struct {
			proof
			Lobby string `json:"lobby_id"`
			Host  string `json:"host"`
			Port  int    `json:"port"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/session/challenges/register":
			if input.Lobby != "avl" || input.Deployment != "standalone" || input.Host != "localhost.test" || input.Port != 5123 {
				t.Errorf("wrong destination: %+v", input)
			}
			registered.Store(&input.proof)
			reply(200, map[string]any{"expires_at": time.Now().Add(5 * time.Second)})
		case "/v1/session/challenges/consume":
			if want := registered.Load(); want == nil || input.proof != *want {
				t.Error("consume did not carry original proof")
			}
			if polls.Add(1) == 1 || !approved.Load() {
				reply(202, map[string]any{})
				return
			}
			reply(200, map[string]any{"issuer": "gyllir", "selected_profile": map[string]string{"id": profile, "name": "棋手"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fixture.Close()

	cfg := Config{
		APIURL: fixture.URL, CoreURL: fixture.URL, ClientID: "avalon-enhanced",
		Issuer: "gyllir", Deployment: "standalone", Lobby: "avl", Host: "localhost.test", Port: 5123,
	}
	api, err := newAPI(cfg, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	api.http = fixture.Client()
	admission := &Admission{config: cfg, api: api, tls: fixture.TLS, room: func() RoomObservation {
		return RoomObservation{Capacity: 4, Open: true}
	}}

	exchange := func(t *testing.T, enhanced bool, conversation func(net.Conn)) *Identity {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		_ = client.SetDeadline(time.Now().Add(6 * time.Second))
		type accepted struct {
			id     *Identity
			native []byte
			err    error
		}
		outcome := make(chan accepted, 1)
		go func() {
			conn, id, err := admission.Accept(context.Background(), server)
			if err != nil {
				outcome <- accepted{err: err}
				return
			}
			buf := make([]byte, 8)
			_, err = io.ReadFull(conn, buf)
			outcome <- accepted{id: id, native: buf, err: err}
		}()
		if enhanced {
			client = tls.Client(client, &tls.Config{InsecureSkipVerify: true}) // The fixture uses a self-signed certificate.
		}
		conversation(client)
		native := []byte{0, 0, 0, 0, 0, 0, 0, 160}
		if _, err := client.Write(native); err != nil {
			t.Fatal(err)
		}
		got := <-outcome
		if got.err != nil || !bytes.Equal(got.native, native) {
			t.Fatalf("native stream changed: %x, %v", got.native, got.err)
		}
		return got.id
	}

	if id := exchange(t, false, func(net.Conn) {}); id != nil {
		t.Fatal("stock was marked verified")
	}
	id := exchange(t, true, func(conn net.Conn) {
		if err := writeFrame(conn, 2, map[string]any{"type": "hello", "lobby_id": "avl", "host": "LOCALHOST.TEST.", "port": 5123}); err != nil {
			t.Fatal(err)
		}
		challenge := readTestFrame(t, conn)
		raw, err := base64.RawURLEncoding.DecodeString(challenge["challenge"])
		sum := sha256.Sum256(raw)
		sent := registered.Load()
		if err != nil || len(raw) != 32 || sent == nil || sent.Digest != base64.RawURLEncoding.EncodeToString(sum[:]) ||
			sent.Attempt != challenge["attempt_id"] || challenge["type"] != "challenge" {
			t.Fatalf("invalid challenge: %v", challenge)
		}
		approved.Store(true)
		ready := readTestFrame(t, conn)
		if ready["type"] != "ready" || ready["attempt_id"] != sent.Attempt || polls.Load() < 2 {
			t.Fatalf("invalid ready: %v", ready)
		}
	})
	if id == nil || id.ID != admission.effectiveID(profile) || id.Name != "棋手" {
		t.Fatalf("invalid bound identity: %+v", id)
	}
}

func readTestFrame(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	var length uint32
	if err := binary.Read(r, binary.BigEndian, &length); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatal(err)
	}
	var fields struct {
		Version   int    `json:"v"`
		Type      string `json:"type"`
		Attempt   string `json:"attempt_id"`
		Challenge string `json:"challenge"`
		Ports     *[]int `json:"transfer_ports"`
	}
	if err := json.Unmarshal(payload, &fields); err != nil || (fields.Version != 2 && fields.Version != 3) ||
		(fields.Type == "ready" && (fields.Ports == nil || len(*fields.Ports) != 0)) {
		t.Fatalf("invalid control response: %s", payload)
	}
	return map[string]string{"type": fields.Type, "attempt_id": fields.Attempt, "challenge": fields.Challenge}
}

func TestSelectionRejectsDuplicateFieldsAndTransfer(t *testing.T) {
	for _, body := range []string{
		`{"v":2,"type":"hello","lobby_id":"avl","host":"localhost.test","port":5123,"port":5124}`,
		`{"v":2,"type":"hello","lobby_id":"avl","host":"localhost.test","port":5123,"previous_attempt_id":"abc"}`,
		`{"v":1,"type":"hello","lobby_id":"avl","host":"localhost.test","port":5123}`,
	} {
		wire := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
		if _, _, _, err := readHello(bytes.NewReader(wire)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestRegistrationReservesVerifiedID(t *testing.T) {
	a := Admission{config: Config{Issuer: "test", Deployment: "standalone"}}
	verified := Identity{ID: a.effectiveID("profile"), Name: "棋手"}
	nativeRegistration := func(id string) []byte {
		prefix := append(appendUTF(nil, "com.corrodinggames.rts"), make([]byte, 12)...)
		credentials := append(appendUTF(prefix, "TypedName"), 1)
		client := appendUTF(appendUTF(credentials, "password-hash"), "client")
		return append(appendUTF(client, id), 1, 2, 3)
	}
	native := nativeRegistration(strings.Repeat("0", 64))
	if output, err := Registration(native, nil); err != nil || !bytes.Equal(native, output) {
		t.Fatal("normal native registration changed")
	}
	if _, err := Registration(nativeRegistration(strings.ToLower(verified.ID)), nil); err == nil {
		t.Fatal("offline registration used a reserved identity")
	}
	got, err := Registration(native, &verified)
	want, _, _ := bytes.Cut(native, []byte("TypedName"))
	want = appendUTF(want[:len(want)-2:len(want)-2], verified.Name)
	want = append(want, 1)
	want = appendUTF(appendUTF(appendUTF(want, "password-hash"), "client"), verified.ID)
	want = append(want, 1, 2, 3)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("projected registration = %x, err = %v", got, err)
	}
}
