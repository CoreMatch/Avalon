package app

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/standalonegyllir"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

func startStandaloneProjection(admission *standalonegyllir.Admission, lobby *room.ServerRoom) error {
	ready := helperReadyProbe()
	server, err := admission.Projection(os.Getenv("AVALON_STANDALONE_GYLLIR_PROJECTION_SECRET"), func() standalonegyllir.RoomObservation {
		state := lobby.Snapshot()
		return standalonegyllir.RoomObservation{
			Generation: strconv.FormatInt(lobby.CreatedAt.UnixNano(), 10),
			Players:    lobby.PlayerManage.PlayerGroup.Size(), Capacity: state.MaxPlayer,
			Open: admission.Listening() && ready != nil && ready() &&
				!global.Config.CascadeHideRoom && global.ConfigServer.Passwd == "",
			InGame: state.IsStartGame,
		}
	})
	if err != nil {
		return fmt.Errorf("standalone Gyllir projection: %w", err)
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return fmt.Errorf("standalone Gyllir projection bind: %w", err)
	}
	previous := global.CloseServerHook
	global.CloseServerHook = func() {
		_ = server.Close()
		previous()
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("[Gyllir]", "standalone projection server: {0}", err)
		}
	}()
	return nil
}
