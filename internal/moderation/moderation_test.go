package moderation

import (
	"context"
	"errors"
	"testing"

	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game"
	"github.com/CoreMatch/Avalon/internal/game/player"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/io/packet"
	"github.com/CoreMatch/Avalon/internal/waitingroom"
)

type moderationTestConn struct {
	ip    string
	kicks []string
	msgs  []string
}

func (c *moderationTestConn) SendSystemMessage(text string) error {
	c.msgs = append(c.msgs, text)
	return nil
}
func (c *moderationTestConn) SendChatMessage(_, _ string, _ int) error { return nil }
func (c *moderationTestConn) SendKick(reason string) error {
	c.kicks = append(c.kicks, reason)
	return nil
}
func (c *moderationTestConn) SendRelayServerType(string, func(string)) {}
func (c *moderationTestConn) SendPacket(*packet.Packet)                {}
func (c *moderationTestConn) SendJumpToAnotherServer(string)           {}
func (c *moderationTestConn) IP() string                               { return c.ip }
func (c *moderationTestConn) UseConnectionAgreement() string           { return "TCP" }

func setupModeration(t *testing.T) (*Manager, *room.ServerRoom) {
	t.Helper()
	oldCore, oldRoom, oldWaiting, oldModeration := global.Core, room.Default(), waitingroom.Default(), Default()
	global.Core = &global.Application{Admin: global.NewAdministration()}
	r := room.NewServerRoom(game.NewGameSession("mod-room", nil))
	room.SetDefault(r)
	manager := NewManager()
	SetDefault(manager)
	wr := waitingroom.NewManager()
	gen := waitingroom.NewGeneration(r.RoomID, r.CreatedAt)
	r.RoomGeneration = gen
	wr.Configure(waitingroom.RoleWaitingRoomHost,
		waitingroom.NewActor(waitingroom.RoleWaitingRoomHost, r.RoomID, gen, waitingroom.DefaultLabelEN))
	waitingroom.SetDefault(wr)
	t.Cleanup(func() {
		global.Core = oldCore
		room.SetDefault(oldRoom)
		waitingroom.SetDefault(oldWaiting)
		SetDefault(oldModeration)
	})
	return manager, r
}

func addModerationPlayer(r *room.ServerRoom, id, name string) (*player.Player, *moderationTestConn) {
	data := player.NewData()
	data.Apply(func(d *player.Data) {
		d.ConnectHexID = id
		d.Name = name
	})
	con := &moderationTestConn{ip: "203.0.113.7"}
	p := r.PlayerManage.AddAbstractPlayer(con, data, nil)
	p.SetPosition(r.PlayerManage.PlayerGroup.Size())
	return p, con
}

func TestExecuteRecordsRealInitiatorAndSystemExecutor(t *testing.T) {
	manager, r := setupModeration(t)
	target, con := addModerationPlayer(r, "target1", "Target")

	result, err := manager.Execute(context.Background(), Request{
		ActionID:     "act-1",
		Initiator:    Initiator{ID: "operator-7", Name: "Alice", Authority: AuthorityCommand, Authenticated: true},
		Target:       Target{ID: target.ConnectHexID(), Name: target.Name()},
		TargetPlayer: target,
		Sanction:     SanctionKick,
		Scope:        ScopeLocal,
		Reason:       "test kick",
		Allowed:      true,
	})
	if err != nil || result.Status != OutcomeApplied {
		t.Fatalf("Execute = %#v, %v", result, err)
	}
	if len(con.kicks) != 1 || con.kicks[0] != "System host: test kick" {
		t.Fatalf("kick packets = %#v", con.kicks)
	}
	if result.Record.Initiator.ID != "operator-7" || result.Record.Authority != AuthorityCommand ||
		result.Record.ExecutorName != waitingroom.DefaultLabelEN ||
		result.Record.ExecutorRole != waitingroom.RoleWaitingRoomHost {
		t.Fatalf("audit identity = %#v", result.Record)
	}
}

func TestExecuteIdempotentReplayAndConflict(t *testing.T) {
	manager, r := setupModeration(t)
	target, con := addModerationPlayer(r, "target2", "Target")
	req := Request{
		ActionID:     "act-2",
		Initiator:    Initiator{ID: "console", Name: "console", Authority: AuthorityConsole, Authenticated: true},
		Target:       Target{ID: target.ConnectHexID()},
		TargetPlayer: target,
		Sanction:     SanctionKick,
		Scope:        ScopeLocal,
		Allowed:      true,
	}
	first, err := manager.Execute(context.Background(), req)
	if err != nil || first.Status != OutcomeApplied {
		t.Fatalf("first Execute = %#v, %v", first, err)
	}
	replayed, err := manager.Execute(context.Background(), req)
	if err != nil || replayed.Status != OutcomeApplied {
		t.Fatalf("replay Execute = %#v, %v", replayed, err)
	}
	if len(con.kicks) != 1 {
		t.Fatalf("replayed action enforced %d times", len(con.kicks))
	}
	conflictReq := req
	conflictReq.Reason = "changed"
	conflict, err := manager.Execute(context.Background(), conflictReq)
	if !errors.Is(err, ErrConflict) || conflict.Status != OutcomeConflict || len(con.kicks) != 1 {
		t.Fatalf("conflict Execute = %#v, %v; kicks=%d", conflict, err, len(con.kicks))
	}
}

func TestExecuteDeniedAndStaleAreAudited(t *testing.T) {
	manager, r := setupModeration(t)
	target, _ := addModerationPlayer(r, "target3", "Target")

	denied, err := manager.Execute(context.Background(), Request{
		ActionID:     "act-denied",
		Initiator:    Initiator{ID: "player-3", Name: "Mallory", Authority: AuthorityCommand, Authenticated: true},
		TargetPlayer: target,
		Sanction:     SanctionKick,
		Scope:        ScopeLocal,
		Allowed:      false,
	})
	if !errors.Is(err, ErrDenied) || denied.Status != OutcomeDenied {
		t.Fatalf("denied Execute = %#v, %v", denied, err)
	}

	stale, err := manager.Execute(context.Background(), Request{
		ActionID:  "act-stale",
		Initiator: Initiator{ID: "console", Name: "console", Authority: AuthorityConsole, Authenticated: true},
		Target:    Target{ID: "missing"},
		Sanction:  SanctionKick,
		Scope:     ScopeLocal,
		Allowed:   true,
	})
	if !errors.Is(err, ErrStale) || stale.Status != OutcomeStale {
		t.Fatalf("stale Execute = %#v, %v", stale, err)
	}

	reader, _ := NewReader("audit")
	records, err := manager.Audit(reader)
	if err != nil || len(records) != 2 {
		t.Fatalf("Audit = %#v, %v", records, err)
	}
	if records[0].Result != OutcomeDenied || records[1].Result != OutcomeStale {
		t.Fatalf("audit outcomes = %#v", records)
	}
	if records[0].RoomGeneration == "" || records[0].RoomGeneration != r.RoomGeneration {
		t.Fatalf("denied audit generation = %q, want %q", records[0].RoomGeneration, r.RoomGeneration)
	}
	if _, err := manager.Audit(nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("nil reader Audit error = %v", err)
	}
	if _, err := NewReader("player"); !errors.Is(err, ErrDenied) {
		t.Fatalf("player audit reader unexpectedly allowed")
	}
}

func TestImplicitGenerationScopesActionID(t *testing.T) {
	manager, r := setupModeration(t)
	target, _ := addModerationPlayer(r, "target4", "Target")
	req := Request{
		ActionID:     "act-generation",
		Initiator:    Initiator{ID: "console", Name: "console", Authority: AuthorityConsole, Authenticated: true},
		Target:       Target{ID: target.ConnectHexID()},
		TargetPlayer: target,
		Sanction:     SanctionKick,
		Scope:        ScopeLocal,
		Allowed:      true,
	}
	first, err := manager.Execute(context.Background(), req)
	if err != nil || first.Status != OutcomeApplied || first.Record.RoomGeneration != r.RoomGeneration {
		t.Fatalf("first Execute = %#v, %v", first, err)
	}
	newGeneration := waitingroom.NewGeneration(r.RoomID, r.CreatedAt.Add(1))
	r.RoomGeneration = newGeneration
	waitingroom.Reassign(waitingroom.RoleWaitingRoomHost,
		waitingroom.NewActor(waitingroom.RoleWaitingRoomHost, r.RoomID, newGeneration, waitingroom.DefaultLabelEN))
	conflict, err := manager.Execute(context.Background(), req)
	if !errors.Is(err, ErrConflict) || conflict.Status != OutcomeConflict {
		t.Fatalf("cross-generation replay = %#v, %v", conflict, err)
	}
	if conflict.Record.RoomGeneration != newGeneration {
		t.Fatalf("conflict record generation = %q, want %q", conflict.Record.RoomGeneration, newGeneration)
	}
}
