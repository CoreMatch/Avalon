package gameserver

import (
	"context"
	"strings"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/invitation"
	gameio "github.com/CoreMatch/Avalon/internal/io"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/net/core"
	"github.com/CoreMatch/Avalon/internal/standalonegyllir"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

const preregisterQueryTimeout = 5 * time.Second

// handlePreregisterQuery negotiates session_invitation_state_v1 and consumes
// a Normal-mode selection reference for a standalone entry. It returns false
// when the connection must be closed without forwarding the packet.
func (g *GameVersionServer) handlePreregisterQuery(p *packet.Packet) bool {
	channel := g.ConnectionAgreement.Channel
	if channel == nil || !channel.DirectGyllir {
		return true
	}
	query, ok := extractPreregisterQuery(p.Bytes)
	if !ok {
		return true
	}
	parsed, err := standalonegyllir.ParsePreregisterQuery(query)
	if err != nil {
		g.rejectPreregister("This invitation is unavailable.")
		return false
	}
	if parsed.Selection != "" {
		admission := standalonegyllir.Default()
		if admission == nil {
			g.rejectPreregister("This invitation is unavailable.")
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), preregisterQueryTimeout)
		err = admission.BindSelection(ctx, parsed.Selection)
		cancel()
		if err != nil {
			log.Warnf("[GameServer]", "normal selection bind failed: {0}", err)
			g.rejectPreregister("This invitation is unavailable.")
			return false
		}
	}
	if parsed.Invitation {
		g.enableInvitationExtension()
	}
	if parsed.Forward != query {
		body, ok := rewritePreregisterQuery(p.Bytes, parsed.Forward)
		if !ok {
			g.rejectPreregister("This invitation is unavailable.")
			return false
		}
		p.Bytes = body
	}
	return true
}

func (g *GameVersionServer) rejectPreregister(reason string) {
	_ = g.SendKick(reason)
	g.Disconnect()
}

func (g *GameVersionServer) enableInvitationExtension() {
	g.invitationMu.Lock()
	defer g.invitationMu.Unlock()
	if !g.invitationNegotiated {
		g.invitationNegotiated = true
		g.invitationNonce = invitation.NewNonce()
	}
}

func (g *GameVersionServer) invitationEnabled() bool {
	g.invitationMu.Lock()
	defer g.invitationMu.Unlock()
	return g.invitationNegotiated
}

// subscribeInvitation registers an admitted standalone connection. Negotiated
// clients receive extension state; every admitted client receives the stock
// private message once per genuine assignment.
func (g *GameVersionServer) subscribeInvitation() {
	channel := g.ConnectionAgreement.Channel
	if channel == nil || !channel.DirectGyllir {
		return
	}
	g.invitationMu.Lock()
	if g.invitationSubscribed {
		g.invitationMu.Unlock()
		return
	}
	nonce := g.invitationNonce
	var sendState func([]byte) error
	if g.invitationNegotiated && nonce != "" {
		sendState = g.SendInvitationState
	}
	g.invitationSubscribed = true
	g.invitationMu.Unlock()
	unsubscribe := invitation.Default().Subscribe(nonce, sendState, g.SendStockInvitation)
	g.invitationMu.Lock()
	if g.invitationUnsubscribe == nil {
		g.invitationUnsubscribe = unsubscribe
		g.invitationMu.Unlock()
		return
	}
	g.invitationMu.Unlock()
	unsubscribe()
}

func (g *GameVersionServer) unsubscribeInvitation() {
	g.invitationMu.Lock()
	unsubscribe := g.invitationUnsubscribe
	g.invitationUnsubscribe = nil
	g.invitationSubscribed = false
	g.invitationMu.Unlock()
	if unsubscribe != nil {
		unsubscribe()
	}
}

// SendInvitationState writes one strict state object to a negotiated peer.
func (g *GameVersionServer) SendInvitationState(body []byte) error {
	if len(body) < 1 || len(body) > invitation.MaxMessage || g.ConnectionAgreement.IsClosed() {
		return invitation.ErrInvalidState
	}
	pkt := packet.NewPacket(packettype.PACKET_SESSION_INVITATION_STATE, body)
	if err := g.ConnectionAgreement.Send(pkt); err != nil {
		go g.Disconnect()
		return err
	}
	return nil
}

// SendStockInvitation uses the existing private system-message path. It is
// never broadcast and never included in a kick message.
func (g *GameVersionServer) SendStockInvitation(code string) error {
	if g.ConnectionAgreement.IsClosed() {
		return invitation.ErrInvalidState
	}
	message := "Invitation code: " + code
	if strings.HasPrefix(strings.ToLower(global.ServerCountry), "zh") {
		message = "房间邀请码：" + code
	}
	np := g.netPacket()
	if np == nil {
		return core.ErrNotImplemented
	}
	pkt, err := np.GetSystemMessagePacket(message)
	if err != nil {
		return err
	}
	if err := g.ConnectionAgreement.Send(pkt); err != nil {
		go g.Disconnect()
		return err
	}
	return nil
}

func extractPreregisterQuery(body []byte) (string, bool) {
	stream := gameio.NewGameInputStreamFromBytes(body, 0)
	_ = stream.ReadString()
	packetVersion := int(stream.ReadInt())
	_ = stream.ReadInt()
	if packetVersion >= 1 {
		if len(stream.ReadNBytes(4)) != 4 {
			return "", false
		}
	}
	if packetVersion >= 2 {
		return stream.ReadIsString(), true
	}
	return "", false
}

func rewritePreregisterQuery(body []byte, query string) ([]byte, bool) {
	stream := gameio.NewGameInputStreamFromBytes(body, 0)
	serverID := stream.ReadString()
	packetVersion := stream.ReadInt()
	clientVersion := stream.ReadInt()
	var skipped []byte
	if packetVersion >= 1 {
		skipped = stream.ReadNBytes(4)
		if len(skipped) != 4 {
			return nil, false
		}
	}
	if packetVersion < 2 {
		return nil, false
	}
	_ = stream.ReadIsString()
	tail := stream.ReadAllBytes()
	out := gameio.NewGameOutputStream()
	out.WriteString(serverID)
	out.WriteInt(packetVersion)
	out.WriteInt(clientVersion)
	if packetVersion >= 1 {
		out.WriteBytes(skipped)
	}
	out.WriteIsString(query)
	out.WriteBytes(tail)
	return out.GetByteArray(), true
}
