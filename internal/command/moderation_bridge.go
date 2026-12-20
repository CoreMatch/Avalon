package command

import (
	"context"
	"time"

	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/moderation"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

// playerModeration routes a player-issued action through the waiting-room
// system host. The initiator is always the real authenticated player; the
// system host is only the executor. Other rooms keep their original path.
func playerModeration(initiator *player.Player, authority moderation.Authority, sanction moderation.Sanction, target *player.Player, duration time.Duration, reason, publicReason string, broadcast *bool, allowed bool) (bool, error) {
	if !waitingroom.IsWaitingRoom() {
		return false, nil
	}
	if initiator == nil {
		return true, moderation.ErrDenied
	}
	req := moderation.Request{
		Initiator: moderation.Initiator{
			ID:            initiator.ConnectHexID(),
			Name:          initiator.Name(),
			Authority:     authority,
			Authenticated: true,
		},
		Sanction:     sanction,
		Scope:        moderation.ScopeLocal,
		Duration:     duration,
		Reason:       reason,
		PublicReason: publicReason,
		Broadcast:    broadcast,
		Allowed:      allowed,
	}
	if target != nil {
		req.Target = moderation.Target{ID: target.ConnectHexID(), Name: target.Name()}
		req.TargetPlayer = target
	}
	_, err := moderation.Default().Execute(context.Background(), req)
	return true, err
}
