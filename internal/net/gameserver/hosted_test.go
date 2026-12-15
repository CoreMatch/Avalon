package gameserver

import (
	"slices"
	"testing"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/io/packettype"
	"github.com/CoreMatch/Avalon/internal/net/core"
)

type hostedIdentity string

func (id hostedIdentity) PlayerID() string     { return string(id) }
func (id hostedIdentity) AllowPacket(int) bool { return id != "" }

type hostedHelper struct {
	mockHelper
	grants []bool
}

func (h *hostedHelper) ConnRemoteHost(_, _ string, host bool) error {
	h.grants = append(h.grants, host)
	return nil
}

func TestHostedCreatorPanelIsGrantedOnlyAfterRegistration(t *testing.T) {
	originalCreator := global.Config.CascadeHostedCreatorID
	global.Config.CascadeHostedCreatorID = "creator"
	t.Cleanup(func() {
		global.Config.CascadeHostedCreatorID = originalCreator
		hostedCreatorConnection.Store(nil)
	})
	helper := &hostedHelper{}
	creator, _ := newTestServer(t, helper)
	creator.ConnectionAgreement.Channel = &core.Channel{Gate: hostedIdentity("creator")}
	registration := &packet.Packet{Type: packettype.REGISTER_PLAYER}
	creator.ReceivePacket(registration)
	creator.ReceivePacket(registration)
	if !slices.Equal(helper.grants, []bool{false}) || len(helper.packets) != 1 {
		t.Fatalf("registration produced grants %v and %d forwarded packets", helper.grants, len(helper.packets))
	}
	creator.projectHostedCreator()
	if !slices.Equal(helper.grants, []bool{false, true}) {
		t.Fatalf("confirmed creator grants = %v", helper.grants)
	}
}
