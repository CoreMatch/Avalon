package gameserver

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	gameio "github.com/CoreMatch/Avalon/internal/io"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/net/core"
	"github.com/CoreMatch/Avalon/internal/standalonesignin"
)

func TestStandaloneNativeSignInOwnsPromptAndChatGate(t *testing.T) {
	const id = "123456789abc123456789abc12345678"
	var verified atomic.Int32
	var active atomic.Bool
	active.Store(true)
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			_, _ = io.WriteString(w, `{"access_token":"service","expires_in":300}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer service" {
			t.Error("Core request not authenticated")
		}
		switch r.URL.Path {
		case "/internal/verify-credentials":
			verified.Add(1)
			var input map[string]string
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["identifier"] != "pilot" || input["password"] != "  fixture pass  " {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"UUID":"`+id+`"}`)
		case "/internal/rw/account-status":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"active": active.Load()}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(issuer.Close)
	service, err := standalonesignin.New(issuer.URL, "avalon", "fixture-secret", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := standalonesignin.Default()
	standalonesignin.SetDefault(service)
	t.Cleanup(func() { standalonesignin.SetDefault(old) })
	globalConfig := global.Config
	global.Config.CascadeEnable = false
	global.Config.CommandCutover = false
	global.Config.StandaloneAccounts = &bean.StandaloneAccountConfig{}
	t.Cleanup(func() { global.Config = globalConfig })
	helper := &mockHelper{}
	g, wire := newTestServer(t, helper)
	bindTestPlayer(t, g, "native-id", "Pilot")
	// Use the existing fake UDP writer to observe packets, while marking the
	// connection as unproxied as the production listener does.
	g.ConnectionAgreement.Channel = &core.Channel{}
	protocol := &HeadlessTypeConnect{con: g}
	chat := func(text string) {
		t.Helper()
		buf := gameio.NewGameOutputStream()
		buf.WriteString(text)
		if err := protocol.ProcessConnect(buf.CreatePacket(packettype.CHAT_RECEIVE)); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(id int32, text string) {
		t.Helper()
		buf := gameio.NewGameOutputStream()
		buf.WriteByte(1)
		buf.WriteInt(id)
		buf.WriteString(text)
		if err := protocol.ProcessConnect(buf.CreatePacket(packettype.RELAY_118_117_RETURN)); err != nil {
			t.Fatal(err)
		}
	}
	prompt := func() int32 {
		t.Helper()
		messages := wire.snapshot()
		last := messages[len(messages)-1]
		if last.Type.TypeInt() != int(packettype.RELAY_117) {
			t.Fatal("missing native input prompt")
		}
		return int32(binary.BigEndian.Uint32(last.Bytes[1:5]))
	}
	chat("blocked")
	chat("/login")
	first := prompt()
	reply(first, "pilot")
	second := prompt()
	if first == second {
		t.Fatal("prompt id reused")
	}
	reply(first, "old reply")
	reply(second, "  fixture pass  ")
	reply(second, "replay")
	if verified.Load() != 1 || g.directAccount.account != id {
		t.Fatal("sign-in or replay protection failed")
	}
	chat("allowed")
	active.Store(false)
	g.directAccount.checkAfter = time.Time{}
	chat("revoked")
	for _, p := range helper.packets {
		if p.ptype == int(packettype.CHAT_RECEIVE) {
			t.Fatal("standalone chat reached the engine")
		}
	}
	count := 0
	for _, packet := range wire.snapshot() {
		if packet.Type.TypeInt() == int(packettype.CHAT) && strings.Contains(string(packet.Bytes), "allowed") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("client received %d authorized chat packets", count)
	}
}
