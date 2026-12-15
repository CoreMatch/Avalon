package gameserver

import (
	"sync/atomic"

	"github.com/CoreMatch/Avalon/internal/util/log"
)

type remoteHostProjector interface {
	ConnRemoteHost(room, conn string, host bool) error
}

// A managed Avalon process serves one room and the creator's grant is never
// transferred. Keep the original connection as the holder until process exit.
var hostedCreatorConnection atomic.Pointer[GameVersionServer]

func (g *GameVersionServer) boundPlayerID() string {
	channel := g.ConnectionAgreement.Channel
	if channel != nil {
		if gate, ok := channel.Gate.(interface{ PlayerID() string }); ok {
			return gate.PlayerID()
		}
	}
	return ""
}

func (g *GameVersionServer) prepareHostedRegistration(helper HelperBackend) bool {
	if !g.hostedRegistered.CompareAndSwap(false, true) {
		return false
	}
	projector, ok := helper.(remoteHostProjector)
	if !ok || g.boundPlayerID() == "" {
		g.rejectHostedRegistration()
		return false
	}
	if err := projector.ConnRemoteHost(g.room.RoomID, g.connID, false); err != nil {
		log.Errorf("[GameServer]", "prepare managed host projection: {0}", err)
		g.rejectHostedRegistration()
		return false
	}
	return true
}

func (g *GameVersionServer) projectHostedCreator() {
	if g.ConnectionAgreement.IsClosed() {
		return
	}
	projector, ok := currentHelper().(remoteHostProjector)
	if !ok || !hostedCreatorConnection.CompareAndSwap(nil, g) {
		g.rejectHostedRegistration()
		return
	}
	if err := projector.ConnRemoteHost(g.room.RoomID, g.connID, true); err != nil {
		log.Errorf("[GameServer]", "project managed room host: {0}", err)
		g.rejectHostedRegistration()
	}
}

func (g *GameVersionServer) rejectHostedRegistration() {
	_ = g.SendKick("The hosted room could not confirm your connection. Please return to the lobby.")
	g.Disconnect()
}
