package gameserver

import (
	"errors"
	"fmt"
	"strings"

	"github.com/CoreMatch/Avalon/internal/game/external"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/util/log"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// waitingHostBackend is implemented by external.Backend (v5 Helper protocol).
type waitingHostBackend interface {
	ConnWaitingHost(room, role, generation, label string) (bool, error)
}

// capabilityReporter reports the negotiated Helper handshake capabilities.
type capabilityReporter interface {
	Capabilities() []string
}

// ApplyWaitingRoomHost binds the active waiting-room actor to the resident
// Helper through the negotiated waiting_room_host_v1 capability. A missing
// capability or mismatched generation marks the waiting room unready instead
// of admitting humans to a broken lobby.
func ApplyWaitingRoomHost() error {
	actor, ok := waitingroom.Current()
	if !ok {
		return nil
	}
	r := room.Default()
	if r == nil {
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return errors.New("waiting room: no default room")
	}
	if r.RoomGeneration != actor.Generation {
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return fmt.Errorf("waiting room: room generation %q does not match actor generation %q", r.RoomGeneration, actor.Generation)
	}
	helper := currentHelper()
	if helper == nil {
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return errors.New("waiting room: helper is unavailable")
	}
	backend, ok := helper.(waitingHostBackend)
	if !ok {
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return errors.New("waiting room: helper does not support waiting host presentation")
	}
	if reporter, ok := helper.(capabilityReporter); ok {
		found := false
		for _, capability := range reporter.Capabilities() {
			if capability == waitingroom.Capability {
				found = true
				break
			}
		}
		if !found {
			waitingroom.Default().MarkUnavailable(actor.Generation)
			return fmt.Errorf("waiting room: helper lacks %s capability", waitingroom.Capability)
		}
	} else {
		// Unknown backends cannot prove the negotiated capability.
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return errors.New("waiting room: helper capabilities are unknown")
	}
	nativeRow, err := backend.ConnWaitingHost(r.RoomID, actor.Role, actor.Generation, actor.Label)
	if err != nil {
		waitingroom.Default().MarkUnavailable(actor.Generation)
		return fmt.Errorf("waiting room: apply host presentation: %w", err)
	}
	waitingroom.Default().MarkApplied(actor.Generation, nativeRow)
	log.Infof("[GameServer]", "waiting room host presentation applied (generation {0}, native_row={1})", actor.Generation, nativeRow)
	return nil
}

func handleWaitingHostEvent(ev *external.EventMessage) {
	payload, err := external.DecodeWaitingHost(ev)
	if err != nil {
		log.Errorf("[GameServer]", "decode waiting.host: {0}", err)
		return
	}
	if payload.Role != waitingroom.RoleWaitingRoomHost {
		return
	}
	if !waitingroom.GenerationMatches(payload.Generation) {
		log.Warnf("[GameServer]", "ignore waiting.host for stale generation {0}", payload.Generation)
		return
	}
	waitingroom.Default().MarkApplied(payload.Generation, payload.NativeRow)
}

// waitingRoomQuickAction consumes stock native room controls in the waiting
// room instead of letting them become chat, votes or plugin input.
func waitingRoomQuickAction(message string) bool {
	if !waitingroom.Active() {
		return false
	}
	return strings.HasPrefix(message, "-qc ")
}
