package core

import "testing"

type sanctionGate string

func (g sanctionGate) AllowPacket(int) bool { return true }
func (g sanctionGate) SanctionIP() string   { return string(g) }

func TestForwardedSanctionAddressNeverUsesProxyPeer(t *testing.T) {
	channel := &Channel{Gate: sanctionGate("203.0.113.7")}
	connection := NewAbstractNetConnect(&ConnectionAgreement{IP: "127.0.0.1", Channel: channel})
	if got := connection.SanctionIP(); got != "203.0.113.7" {
		t.Fatalf("proxy connection sanctioned %q instead of the verified player address", got)
	}
	direct := NewAbstractNetConnect(&ConnectionAgreement{IP: "198.51.100.9"})
	if got := direct.SanctionIP(); got != "198.51.100.9" {
		t.Fatalf("direct connection lost its own sanction address: %q", got)
	}
}
