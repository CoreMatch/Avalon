package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/standalonegyllir"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

func standaloneObserver(admission *standalonegyllir.Admission, lobby *room.ServerRoom) func() standalonegyllir.RoomObservation {
	ready := helperReadyProbe()
	return func() standalonegyllir.RoomObservation {
		state := lobby.Snapshot()
		hidden := global.Config.CascadeHideRoom || global.ConfigServer.Passwd != ""
		access := "public"
		if cfg := global.Config.StandaloneGyllir; cfg != nil && cfg.Access != "" {
			access = cfg.Access
		}
		if hidden {
			access = "code-only"
		}
		label := global.Config.ServerName
		if label == "" {
			label = "Avalon"
		}
		joinable := admission.Listening() && ready != nil && ready() && !state.IsStartGame
		return standalonegyllir.RoomObservation{
			Generation: strconv.FormatInt(lobby.CreatedAt.UnixNano(), 10),
			Players:    lobby.PlayerManage.PlayerGroup.Size(),
			Capacity:   state.MaxPlayer,
			Open:       joinable && !hidden,
			Joinable:   joinable,
			InGame:     state.IsStartGame,
			Access:     access,
			Label:      label,
			CreatedAt:  lobby.CreatedAt,
		}
	}
}

func startStandaloneProjection(admission *standalonegyllir.Admission, lobby *room.ServerRoom) error {
	server, err := admission.Projection(os.Getenv("AVALON_STANDALONE_GYLLIR_PROJECTION_SECRET"), standaloneObserver(admission, lobby))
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

func startStandalonePublisher(admission *standalonegyllir.Admission, lobby *room.ServerRoom) (*standalonegyllir.Publisher, error) {
	stateDir := filepath.Join(file.BasePath(), "data", "standalone-gyllir")
	publisher, err := admission.NewPublisher(stateDir, standaloneObserver(admission, lobby))
	if err != nil {
		return nil, fmt.Errorf("standalone Gyllir publisher: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	previous := global.CloseServerHook
	global.CloseServerHook = func() {
		cancel()
		publisher.Stop()
		previous()
	}
	go publisher.Run(ctx)
	return publisher, nil
}
