package gameserver

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/external"
	"github.com/CoreMatch/Avalon/internal/game/manage"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/plugin"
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
		return
	}
	g.hostedHostReady.Store(true)
	g.publishBattleroomAdmission()
}

func (g *GameVersionServer) rejectHostedRegistration() {
	_ = g.SendKick("The hosted room could not confirm your connection. Please return to the lobby.")
	g.Disconnect()
}

func (g *GameVersionServer) canControlHostedRoom() bool {
	return g.IsHostedCreator() && !g.ConnectionAgreement.IsClosed()
}

func (g *GameVersionServer) IsHostedCreator() bool {
	return hostedCreatorConnection.Load() == g && g.hostedHostReady.Load()
}

func (g *GameVersionServer) handleHostedPanel(message string) bool {
	action, found := strings.CutPrefix(message, "-qc ")
	if !found {
		return false
	}
	command, value, _ := strings.Cut(action, " ")
	selfService := command == "-self_move" || command == "-self_team"
	if g.room.Snapshot().IsStartGame || (!selfService && !g.canControlHostedRoom()) {
		_ = g.SendSystemMessage("Only the room host can change a waiting room.")
		return true
	}
	var err error
	switch command {
	case "-move", "-team", "-self_move", "-self_team":
		err = g.applyHostedSeat(command, value, selfService)
	case "-kick":
		err = g.removeHostedPlayer(value)
	case "-addai":
		err = g.room.AddAI()
	case "-start":
		decision := plugin.AdmitGameStart(g.room)
		switch {
		case !decision.Allowed:
			err = errors.New(decision.Reason)
		case !g.canControlHostedRoom():
			err = errors.New("The room host is no longer connected.")
		default:
			err = g.room.StartGame()
		}
	default:
		settings, ok := hostedRoomSettings(action)
		if !ok {
			err = errors.New("This room control or value is unavailable.")
		} else if err = g.room.ApplySettings(settings); err == nil {
			err = g.room.SyncAllPlayer()
		}
	}
	if err != nil {
		_ = g.SendSystemMessage(err.Error())
	}
	return true
}

func (g *GameVersionServer) applyHostedSeat(command, value string, self bool) error {
	const admitted = roomAdmission | pluginAdmission
	if g.admissionChecks.Load() != admitted || g.ConnectionAgreement.IsClosed() {
		return errors.New("You must be admitted to change a player seat.")
	}
	actor, ok := currentHelper().(interface {
		ConnHostedSeat(room, conn string, seat external.HostedSeat) error
	})
	if !ok {
		return errors.New("Seat changes are unavailable.")
	}
	seat, ok := hostedSeatChange(command, strings.Fields(value), self)
	if !ok {
		return errors.New("Invalid seat or team.")
	}
	return actor.ConnHostedSeat(g.room.RoomID, g.connID, seat)
}

func hostedSeatChange(command string, fields []string, self bool) (external.HostedSeat, bool) {
	var seat external.HostedSeat
	if !self {
		if len(fields) == 0 {
			return seat, false
		}
		target, err := strconv.Atoi(fields[0])
		if err != nil || target < 1 {
			return seat, false
		}
		seat.Target = new(target - 1)
		fields = fields[1:]
	}
	if len(fields) == 0 || len(fields) > 2 {
		return seat, false
	}
	if command == "-move" || command == "-self_move" {
		destination, err := strconv.Atoi(fields[0])
		if err != nil || (destination < 1 && destination != -2) {
			return seat, false
		}
		if destination == -2 {
			seat.Team = new(-3)
			return seat, true
		}
		seat.Destination = new(destination - 1)
		if len(fields) == 2 {
			team, err := strconv.Atoi(fields[1])
			if err != nil {
				return seat, false
			}
			if team == -4 {
				team = -3
			}
			seat.Team = new(team)
		}
		return seat, true
	}
	team, err := strconv.Atoi(fields[0])
	if err != nil || len(fields) != 1 || (team < 1 && team != -1) {
		return seat, false
	}
	if team > 0 {
		team--
	}
	seat.Team = new(team)
	return seat, true
}

func (g *GameVersionServer) removeHostedPlayer(value string) error {
	position, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || position < 1 {
		return errors.New("Invalid player seat.")
	}
	target, ok := g.room.PlayerManage.PlayerGroup.Find(func(p *player.Player) bool { return p.Index() == position-1 })
	if !ok || target == g.player {
		return errors.New("This player cannot be removed.")
	}
	if target.IsAi() {
		return g.room.RemovePlayer(position - 1)
	}
	target.KickPlayer("Removed by the room host.", 0)
	return nil
}

func hostedRoomSettings(action string) (game.RoomSettings, bool) {
	var settings game.RoomSettings
	command, value, found := strings.Cut(action, " ")
	if !found {
		return settings, false
	}
	value = strings.TrimSpace(value)
	switch strings.ToLower(command) {
	case "-map":
		settings.BuiltInMap = hostedBuiltInMap(value)
		return settings, settings.BuiltInMap != nil
	case "-ai":
		level, err := strconv.ParseInt(value, 10, 32)
		if err != nil || level < -2 || level > 3 {
			return settings, false
		}
		settings.AIDifficulty = new(int32(level))
	case "-revealedmap":
		if value != "true" && value != "false" {
			return settings, false
		}
		settings.RevealedMap = new(value == "true")
	case "-credits":
		credits, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return settings, false
		}
		switch credits {
		case 0, 1000, 2000, 4000, 5000, 10000, 50000, 100000, 200000:
			settings.Credits = new(int32(credits))
		default:
			return settings, false
		}
	case "-fog":
		switch value {
		case "off":
			settings.Fog = new(int32(0))
		case "basic":
			settings.Fog = new(int32(1))
		case "los":
			settings.Fog = new(int32(2))
		default:
			return settings, false
		}
	case "-income":
		income, err := strconv.ParseFloat(value, 32)
		if err != nil || math.IsNaN(income) || income < 0.5 || income > 3 {
			return settings, false
		}
		settings.Income = new(float32(income))
	case "-nukes", "-sharedcontrol":
		if value != "true" && value != "false" {
			return settings, false
		}
		if strings.EqualFold(command, "-nukes") {
			settings.DisableNuke = new(value == "false")
		} else {
			settings.SharedControl = new(value == "true")
		}
	case "-startingunits":
		units, err := strconv.ParseInt(value, 10, 32)
		if err != nil || units < 1 || units > 5 {
			return settings, false
		}
		settings.StartingUnits = new(int32(units))
	default:
		return settings, false
	}
	return settings, true
}

func hostedBuiltInMap(value string) *game.GameMaps {
	value = strings.Trim(value, "'")
	value = strings.TrimPrefix(value, "maps/skirmish/")
	value = strings.TrimSuffix(value, ".tmx")
	normalize := strings.NewReplacer(" ", "", "_", "", "-", "")
	wanted := normalize.Replace(value)
	var match *game.GameMaps
	for key, entry := range manage.GameMaps {
		name, prefix, ok := strings.Cut(entry, "@")
		if !ok || (!strings.EqualFold(key, wanted) && !strings.EqualFold(normalize.Replace(prefix+name), wanted) && !strings.EqualFold(normalize.Replace(name), wanted)) {
			continue
		}
		if match != nil {
			return nil
		}
		match = &game.GameMaps{MapType: game.DefaultMap, MapName: name, MapPlayer: prefix}
	}
	return match
}
