package gameserver

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	gameio "github.com/CoreMatch/Avalon/internal/io"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/standalonesignin"
)

const firstAccountPrompt = 1 << 30

type directAccountSession struct {
	serial      int32
	active      int32
	deadline    time.Time
	claim       bool
	identifier  string
	account     string
	signedUntil time.Time
	checkAfter  time.Time
}

func (g *GameVersionServer) standaloneAccountService() *standalonesignin.Service {
	ch := g.ConnectionAgreement.Channel
	if ch == nil || ch.Gate != nil || ch.DirectIdentity != nil || global.Config.CascadeEnable {
		return nil
	}
	return standalonesignin.Default()
}

// The direct game connection consumes account input before commands, chat,
// plugins and engine forwarding.
func (g *GameVersionServer) handleDirectAccountChat(accounts *standalonesignin.Service, message string) bool {
	command, ok := plugin.ParsePlayerCommand(message)
	if ok && (command.Source == "" || command.Source == "avalon" || command.Source == "cascade") {
		switch command.Name {
		case "login", "claim":
			if command.Arguments != "" {
				_ = g.SendSystemMessage("Use /login or /claim without credentials to open the sign-in dialog.")
				return true
			}
			if g.directSignedIn(accounts) {
				_ = g.SendSystemMessage("You are already signed in.")
				return true
			}
			g.directAccount.identifier = ""
			g.directAccount.claim = command.Name == "claim"
			if g.directAccount.claim {
				g.openAccountPrompt("Enter the email address for your new account.")
			} else {
				g.openAccountPrompt("Enter your account email or username.")
			}
			return true
		case "logout":
			g.directAccount.account = ""
			g.directAccount.active = 0
			g.directAccount.identifier = ""
			g.ConnectReceiveData.InputPassword = false
			_ = g.SendSystemMessage("You are signed out.")
			return true
		}
	}
	if g.directSignedIn(accounts) {
		return false
	}
	_ = g.SendSystemMessage("Use /login or /claim before chatting.")
	return true
}

func (g *GameVersionServer) directSignedIn(accounts *standalonesignin.Service) bool {
	s := &g.directAccount
	now := time.Now()
	if s.account == "" || !now.Before(s.signedUntil) {
		s.account = ""
		return false
	}
	if now.Before(s.checkAfter) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	active, err := accounts.Active(ctx, s.account)
	if err != nil || !active {
		s.account = ""
		return false
	}
	s.checkAfter = time.Now().Add(30 * time.Second)
	return true
}

func (g *GameVersionServer) openAccountPrompt(text string) {
	s := &g.directAccount
	if s.serial < firstAccountPrompt {
		s.serial = firstAccountPrompt
	}
	if s.serial == 1<<31-1 {
		_ = g.SendSystemMessage("Reconnect to continue signing in.")
		return
	}
	s.serial++
	s.active, s.deadline = s.serial, time.Now().Add(2*time.Minute)
	g.relaySelect = nil
	g.ConnectReceiveData.InputPassword = true
	out := gameio.NewGameOutputStream()
	out.WriteByte(1)
	out.WriteInt(s.active)
	out.WriteString(text)
	g.SendPacket(out.CreatePacket(packettype.RELAY_117))
}

func (g *GameVersionServer) handleDirectAccountReply(p *packet.Packet) bool {
	if len(p.Bytes) < 5 {
		return g.directAccount.active != 0
	}
	id := int32(binary.BigEndian.Uint32(p.Bytes[1:5]))
	if id < firstAccountPrompt {
		return g.directAccount.active != 0
	}
	accounts := g.standaloneAccountService()
	s := &g.directAccount
	if accounts == nil || id != s.active || s.active == 0 {
		return true
	}
	s.active = 0
	g.ConnectReceiveData.InputPassword = false
	if !time.Now().Before(s.deadline) || len(p.Bytes) < 7 || len(p.Bytes) > 1024 ||
		int(binary.BigEndian.Uint16(p.Bytes[5:7])) != len(p.Bytes)-7 {
		s.identifier = ""
		return true
	}
	in := gameio.NewGameInputStreamFromPacket(p, 0)
	in.Skip(5)
	input := in.ReadString()
	if s.identifier == "" {
		identifier := strings.TrimSpace(input)
		if identifier == "" || strings.EqualFold(identifier, "cancel") {
			return true
		}
		s.identifier = identifier
		g.openAccountPrompt("Enter your account password.")
		return true
	}
	identifier := s.identifier
	s.identifier = ""
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	account, err := accounts.SignIn(ctx, g.RegisterPlayerId(), g.IP(), g.Name(), identifier, input, s.claim)
	switch {
	case g.ConnectionAgreement.IsClosed():
		return true
	case errors.Is(err, standalonesignin.ErrRefused):
		_ = g.SendSystemMessage("Sign-in refused. Check your credentials or use /login for an existing link.")
	case errors.Is(err, standalonesignin.ErrBusy):
		_ = g.SendSystemMessage("Wait a moment and try signing in again.")
	case err != nil:
		_ = g.SendSystemMessage("Sign-in is temporarily unavailable.")
	default:
		s.account = account
		s.signedUntil, s.checkAfter = time.Now().Add(12*time.Hour), time.Now().Add(30*time.Second)
		_ = g.SendSystemMessage("Signed in. Use /help for room commands.")
	}
	return true
}
