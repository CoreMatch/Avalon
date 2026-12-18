package gateway

import (
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/io/packettype"
)

func TestTransferContextRegistrationGate(t *testing.T) {
	session := &Session{
		state: StateBound, playerID: "player", forwardingPeer: "trusted",
		forwarded: forwardedState{Method: "local", ExpiresAt: time.Now().Add(time.Minute)},
	}
	if session.acceptsTransferContext("other", "player") || session.acceptsTransferContext("trusted", "other") ||
		!session.acceptsTransferContext("trusted", "player") {
		t.Fatal("transfer is not bound to the game peer and player")
	}
	session.transferContextStarted = true
	register := int(packettype.REGISTER_PLAYER)
	if session.AllowPacket(register) {
		t.Fatal("registration passed before acknowledgement")
	}
	session.transferContextDelivered = true
	if !session.AllowPacket(register) || session.acceptsTransferContext("trusted", "player") {
		t.Fatal("registration or one-use context gate behaved incorrectly")
	}
}
