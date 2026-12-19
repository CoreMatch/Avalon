package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
)

// --- 测试脚手架 ---

// recorder 收集流水线接缝调用 (顺序即"先落盘后调引擎"的证据).
type recorder struct {
	mu        sync.Mutex
	calls     []string
	consulted []bean.OperationCheckInput
	started   []StartSpec
	receipts  []*Receipt
	verdicts  map[string]bean.OperationVerdict
	delays    map[string]time.Duration
	policy    map[string][]bean.PolicyCheck
	startErr  error
	ledgerErr error
	budget    time.Duration
}

func (r *recorder) note(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, what)
}

func (r *recorder) callList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recorder) consult(ctx context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict) {
	r.mu.Lock()
	verdict, configured := r.verdicts[in.PluginSelector]
	delay := r.delays[in.PluginSelector]
	r.consulted = append(r.consulted, in)
	r.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
	r.note("consult:" + in.PluginSelector)
	if !configured {
		verdict = bean.OperationVerdict{Class: bean.VerdictAllow}
	}
	label := in.PluginSelector + ":room.operation.check@1"
	if verdict.Class == bean.VerdictAllow && verdict.CheckedGeneration == "" {
		verdict.CheckedGeneration, verdict.CheckedRevision = in.Generation, in.Revision
	}
	return label, verdict
}

func (r *recorder) start(ctx context.Context, spec StartSpec) error {
	r.mu.Lock()
	r.started = append(r.started, spec)
	err := r.startErr
	r.mu.Unlock()
	r.note("engine:start")
	return err
}

func (r *recorder) ledger(id string, receipt *Receipt) error {
	r.note("ledger:" + receipt.Status)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ledgerErr != nil {
		return r.ledgerErr
	}
	clone := *receipt
	r.receipts = append(r.receipts, &clone)
	return nil
}

func (r *recorder) policyChecks(policyVersion string) []bean.PolicyCheck {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bean.PolicyCheck(nil), r.policy[policyVersion]...)
}

// harness 是一个竞赛托管房条目: 就绪的假子进程 + 已接线的流水线.
type harness struct {
	manager  *Manager
	recorder *recorder
	id       string
	start    time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	launch := func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
		ready(ReadyRoom{BackendID: spec.ID, RoomCode: spec.ID, GameAddress: "127.0.0.1:7777",
			ControlURL: "http://127.0.0.1:9999"})
		<-ctx.Done()
		return nil
	}
	clock := struct {
		mu  sync.Mutex
		now time.Time
	}{now: time.Now().UTC().Truncate(time.Second)}
	manager := NewManager(2, launch)
	manager.SetClock(func() time.Time {
		clock.mu.Lock()
		defer clock.mu.Unlock()
		return clock.now
	})
	t.Cleanup(manager.Stop)
	recorder := &recorder{
		verdicts: map[string]bean.OperationVerdict{},
		delays:   map[string]time.Duration{},
		policy:   map[string][]bean.PolicyCheck{"v1": {{Plugin: "lineup-fixture", Required: true}}},
		budget:   50 * time.Millisecond,
	}
	manager.SetOperationHooks(OperationHooks{
		Consult: recorder.consult,
		Policy:  recorder.policyChecks,
		Budget:  func() time.Duration { return recorder.budget },
		Start:   recorder.start,
		Ledger:  recorder.ledger,
	})
	return &harness{manager: manager, recorder: recorder, start: clock.now}
}

// serviceReservation 预留一个合法竞赛房并等到 ready.
func (h *harness) serviceReservation(t *testing.T) Reservation {
	t.Helper()
	reservation, err := h.manager.Reserve(ReserveRequest{CreatorID: "svc", RequestID: "req-1",
		HostKind: HostKindService, Competition: validCompetition()})
	if err != nil {
		t.Fatalf("reserve service room: %v", err)
	}
	if reservation.ID == "" {
		t.Fatal("service reservation has no id")
	}
	h.id = reservation.ID
	if got := h.waitState(t, "ready"); got != "ready" {
		t.Fatalf("service room never became ready, state=%q", got)
	}
	return reservation
}

func (h *harness) waitState(t *testing.T, want string) string {
	t.Helper()
	for i := 0; i < 500; i++ {
		reservation, err := h.manager.Reservation(h.id)
		if err != nil {
			t.Fatalf("read reservation: %v", err)
		}
		if reservation.State == want {
			return reservation.State
		}
		time.Sleep(2 * time.Millisecond)
	}
	reservation, _ := h.manager.Reservation(h.id)
	return reservation.State
}

func (h *harness) request(t *testing.T) OperationRequest {
	t.Helper()
	return OperationRequest{OperationID: "op-start-1", Generation: h.generation(t), GrantVersion: 1,
		ExpectedRevision: 0, Type: "start",
		Args: json.RawMessage(`{"map":"mp_drought","slots":4}`)}
}

func (h *harness) generation(t *testing.T) string {
	t.Helper()
	reservation, err := h.manager.Reservation(h.id)
	if err != nil {
		t.Fatal(err)
	}
	return reservation.Generation
}

func validCompetition() *bean.HostedCompetition {
	seat0, seat1, seat2, seat3 := 0, 1, 0, 1
	accounts := []string{"ha:10001", "ha:10042", "ha:10107"}
	participants := make([]bean.HostedCompetitionParticipant, 0, 4)
	for i, name := range []string{"lnb", "Mirror", "Kestrel"} {
		ref := accounts[i]
		participants = append(participants, bean.HostedCompetitionParticipant{
			ParticipantRef: "ha:" + strings.TrimPrefix(ref, "ha:"), Name: name,
			AccountRef: &ref, Team: i / 2, Seat: []*int{&seat0, &seat1, &seat2, &seat3}[i]})
	}
	bot := "bot:ai-kira"
	participants = append(participants, bean.HostedCompetitionParticipant{
		ParticipantRef: bot, Name: "AI Kira", Team: 1, Seat: &seat3, Bot: true})
	return &bean.HostedCompetition{
		FixtureID: "fx_autumn_cup_r16_m03", RosterRevision: 2, PolicyVersion: "v1", MaxPlayers: 4,
		Participants: participants}
}

func apiCode(t *testing.T, err error) (string, int) {
	t.Helper()
	var target *APIError
	if !errors.As(err, &target) {
		t.Fatalf("expected *hosted.APIError, got %T: %v", err, err)
	}
	status := httpStatusForCode(target.Code)
	return target.Code, status
}

// httpStatusForCode 复制网关的映射 (绑定失败 409 / 校验 400 / 缺失 404).
func httpStatusForCode(code string) int {
	switch code {
	case CodeReservationNotFound, CodeOperationNotFound:
		return 404
	case CodeGenerationMismatch, CodeGrantRevoked, CodeRevisionStale, CodeOperationIdConflict:
		return 409
	case CodeInternalError:
		return 500
	default:
		return 400
	}
}

// --- 预留 ---

func TestReservePlayerKeepsV110Shape(t *testing.T) {
	h := newHarness(t)
	reservation, err := h.manager.Reserve(ReserveRequest{CreatorID: "creator", RequestID: "req"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(reservation)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "generation") || strings.Contains(string(body), "competition") ||
		strings.Contains(string(body), "hostKind") || strings.Contains(string(body), "creatorId") {
		t.Fatalf("player reservation leaked v1.11 fields: %s", body)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 2 {
		t.Fatalf("player reservation shape changed: %s", body)
	}
	if reservation.ID == "" {
		t.Fatal("player reservation has no id")
	}
	h.id = reservation.ID
	if got := h.waitState(t, "ready"); got != "ready" {
		t.Fatalf("player room state = %q", got)
	}
	// 同 requestId 幂等重放, 不占第二份额度
	again, err := h.manager.Reserve(ReserveRequest{CreatorID: "creator", RequestID: "req"})
	if err != nil || again.ID != reservation.ID {
		t.Fatalf("idempotent replay mismatch: %+v err=%v", again, err)
	}
	if h.manager.Available() != 1 {
		t.Fatalf("capacity double counted: available=%d", h.manager.Available())
	}
}

func TestPlayerReservationsRaceLastSlotAndFenceRecreatedRoom(t *testing.T) {
	var generations atomic.Int64
	manager := NewManager(1, func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
		ready(ReadyRoom{BackendID: spec.ID, RoomCode: "R17", CreatedAt: time.Unix(generations.Add(1), 0).UTC()})
		<-ctx.Done()
		return nil
	})
	t.Cleanup(manager.Stop)
	type attempt struct {
		request ReserveRequest
		room    Reservation
		err     error
	}
	ready := make(chan struct{})
	results := make(chan attempt, 2)
	for _, name := range []string{"first", "second"} {
		go func() {
			<-ready
			request := ReserveRequest{CreatorID: name, RequestID: name, ManagedVisibility: true, NativeServerUUID: "source-lobby-uuid", RoutePeer: name}
			room, err := manager.Reserve(request)
			results <- attempt{request, room, err}
		}()
	}
	close(ready)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, ErrFull) || manager.Available() != 0 {
		t.Fatalf("last slot had incorrect outcomes: winner=%v loser=%v free=%d", winner.err, loser.err, manager.Available())
	}
	wait := func(id, state string) Reservation {
		t.Helper()
		for until := time.Now().Add(2 * time.Second); time.Now().Before(until); {
			room, err := manager.Reservation(id)
			if err == nil && room.State == state {
				return room
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("reservation %s did not become %s", id, state)
		return Reservation{}
	}
	original := wait(winner.room.ID, "ready")
	_, lifetime, err := manager.RoomRoute(original.ID, winner.request.RoutePeer, original.Room.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.RoomRoute(original.ID, loser.request.RoutePeer, original.Room.CreatedAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another peer took the room route: %v", err)
	}
	if _, err := manager.Activate(original.ID, winner.request.CreatorID); err != nil {
		t.Fatal(err)
	}
	manager.Close(original.ID)
	select {
	case <-lifetime.Done():
	default:
		t.Fatal("closing a reservation left an open route lifetime")
	}
	wait(original.ID, "closed")
	replayed, err := manager.Reserve(winner.request)
	if err != nil || replayed.ID != original.ID || replayed.State != "closed" || replayed.NativeServerUUID != winner.request.NativeServerUUID {
		t.Fatalf("replaying the closed reservation returned %+v, %v", replayed, err)
	}
	changed := winner.request
	changed.NativeServerUUID = "different-lobby-uuid"
	if _, err := manager.Reserve(changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("reservation replay changed native identity: %v", err)
	}
	changed = winner.request
	changed.RoutePeer = loser.request.RoutePeer
	if _, err := manager.Reserve(changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("reservation replay changed route owner: %v", err)
	}
	second, err := manager.Reserve(loser.request)
	if err != nil {
		t.Fatal(err)
	}
	replacement := wait(second.ID, "ready")
	if original.Room.RoomCode != replacement.Room.RoomCode || original.Room.CreatedAt.Equal(replacement.Room.CreatedAt) {
		t.Fatal("fixture must reuse the room number with a new generation")
	}
	if _, _, err := manager.RoomRoute(replacement.ID, loser.request.RoutePeer, original.Room.CreatedAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("obsolete generation opened a route to the replacement: %v", err)
	}
	if _, err := manager.Activate(replacement.ID, winner.request.CreatorID); !errors.Is(err, ErrConflict) {
		t.Fatalf("obsolete creator activated replacement: %v", err)
	}
	if _, err := manager.Activate(replacement.ID, loser.request.CreatorID); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetListed(replacement.ID, loser.request.CreatorID, original.Room.CreatedAt, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("obsolete generation published replacement: %v", err)
	}
}

func TestReserveCompetitionValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name        string
		competition *bean.HostedCompetition
		want        string
	}{
		{"missing fixture", &bean.HostedCompetition{RosterRevision: 1, PolicyVersion: "v1",
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"}}}, CodeInvalidOperation},
		{"zero roster", &bean.HostedCompetition{FixtureID: "fx", PolicyVersion: "v1",
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"}}}, CodeInvalidOperation},
		{"empty roster", &bean.HostedCompetition{FixtureID: "fx", RosterRevision: 1, PolicyVersion: "v1"}, CodeInvalidParticipants},
		{"duplicate ref", &bean.HostedCompetition{FixtureID: "fx", RosterRevision: 1, PolicyVersion: "v1",
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"},
				{ParticipantRef: "ha:1", Name: "b", Seat: intPtr(1)}}}, CodeInvalidParticipants},
		{"duplicate seat", &bean.HostedCompetition{FixtureID: "fx", RosterRevision: 1, PolicyVersion: "v1",
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a", Seat: intPtr(0)},
				{ParticipantRef: "ha:2", Name: "b", Seat: intPtr(0)}}}, CodeInvalidParticipants},
		{"over max players", &bean.HostedCompetition{FixtureID: "fx", RosterRevision: 1, PolicyVersion: "v1", MaxPlayers: 1,
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"},
				{ParticipantRef: "ha:2", Name: "b", Seat: intPtr(1)}}}, CodeInvalidParticipants},
		{"no policy", &bean.HostedCompetition{FixtureID: "fx", RosterRevision: 1,
			Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"}}}, CodeInvalidOperation},
		{"competition on player room", validCompetition(), CodeInvalidOperation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := ReserveRequest{CreatorID: "svc", RequestID: "req-" + strings.ReplaceAll(tc.name, " ", "-"),
				HostKind: HostKindPlayer, Competition: tc.competition}
			if tc.name != "competition on player room" {
				req.HostKind = HostKindService
			}
			_, err := h.manager.Reserve(req)
			code, status := apiCode(t, err)
			if code != tc.want || status != 400 {
				t.Fatalf("got %s (%d), want %s (400)", code, status, tc.want)
			}
		})
	}
	if h.manager.Available() != 2 {
		t.Fatalf("rejected reservations consumed capacity: available=%d", h.manager.Available())
	}
}

func TestServiceReservationEcho(t *testing.T) {
	h := newHarness(t)
	reservation := h.serviceReservation(t)
	if !strings.HasPrefix(reservation.Generation, "gen_") || len(reservation.Generation) != len("gen_")+26 {
		t.Fatalf("generation shape: %q", reservation.Generation)
	}
	if reservation.HostKind != HostKindService || reservation.CreatorID != "svc" {
		t.Fatalf("echo identity: %+v", reservation)
	}
	if reservation.Revision == nil || *reservation.Revision != initialRevision {
		t.Fatalf("revision = %v", reservation.Revision)
	}
	if reservation.GrantVersion == nil || *reservation.GrantVersion != initialGrantVersion {
		t.Fatalf("grant = %v", reservation.GrantVersion)
	}
	if reservation.ExpiresAt == nil || !reservation.ExpiresAt.Equal(h.start.Add(DefaultLeaseSeconds*time.Second)) {
		t.Fatalf("expiresAt = %v, want +%ds", reservation.ExpiresAt, DefaultLeaseSeconds)
	}
	if reservation.Competition == nil || reservation.Competition.FixtureID != "fx_autumn_cup_r16_m03" ||
		reservation.Competition.RosterRevision != 2 || reservation.Competition.PolicyVersion != "v1" {
		t.Fatalf("competition echo = %+v", reservation.Competition)
	}
	for _, participant := range reservation.Competition.Participants {
		if participant.Joined {
			t.Fatalf("participant %s joined before any admission", participant.ParticipantRef)
		}
		if participant.ParticipantRef == "" {
			t.Fatalf("participant echo incomplete: %+v", participant)
		}
	}
	body, err := json.Marshal(reservation)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), `{"id":"`) || !strings.Contains(string(body), `"hostKind":"service"`) {
		t.Fatalf("reservation field order: %s", body)
	}
	if idx := strings.Index(string(body), `"competition"`); idx < strings.Index(string(body), `"expiresAt"`) {
		t.Fatalf("competition must follow expiresAt: %s", body)
	}
}

func TestActivateMarksCreatorJoined(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	account := "ha:10042"
	reservation, err := h.manager.Activate(h.id, account)
	if err != nil {
		t.Fatal(err)
	}
	if reservation.State != "active" {
		t.Fatalf("state = %q", reservation.State)
	}
	joined := map[string]bool{}
	for _, participant := range reservation.Competition.Participants {
		joined[participant.ParticipantRef] = participant.Joined
	}
	if !joined["ha:10042"] {
		t.Fatalf("creator not marked joined: %+v", reservation.Competition)
	}
	if joined["ha:10001"] {
		t.Fatalf("unrelated participant marked joined")
	}
}

func TestLeaseRenewAndGrantBinding(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	expires, err := h.manager.Renew(h.id, initialGrantVersion, 60)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if !expires.Equal(h.start.Add(60 * time.Second)) {
		t.Fatalf("renew deadline = %v", expires)
	}
	reservation, _ := h.manager.Reservation(h.id)
	if reservation.ExpiresAt == nil || !reservation.ExpiresAt.Equal(expires) {
		t.Fatalf("echo not refreshed by renew: %v", reservation.ExpiresAt)
	}
	if _, err := h.manager.Renew(h.id, 0, 60); err == nil {
		t.Fatal("grant version 0 must be rejected")
	} else if code, status := apiCode(t, err); code != CodeGrantRevoked || status != 409 {
		t.Fatalf("grant binding = %s (%d)", code, status)
	}
	if _, err := h.manager.Renew("missing", 1, 60); err == nil {
		t.Fatal("unknown reservation must not renew")
	}
	// 玩家房没有竞赛租约
	player, err := h.manager.Reserve(ReserveRequest{CreatorID: "p", RequestID: "p-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.manager.Renew(player.ID, 1, 60); err == nil {
		t.Fatal("player room must refuse renew")
	} else if code, _ := apiCode(t, err); code != CodeInvalidOperation {
		t.Fatalf("player renew code = %s", code)
	}
}

func TestLeaseLossClosesRoomAndFreesCapacity(t *testing.T) {
	launch := func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
		ready(ReadyRoom{BackendID: spec.ID, ControlURL: "http://127.0.0.1:9999"})
		<-ctx.Done()
		return nil
	}
	manager := NewManager(2, launch)
	t.Cleanup(manager.Stop)
	manager.SetLeaseSeconds(1)
	recorder := &recorder{verdicts: map[string]bean.OperationVerdict{}, policy: map[string][]bean.PolicyCheck{}}
	manager.SetOperationHooks(OperationHooks{Consult: recorder.consult, Policy: recorder.policyChecks, Ledger: recorder.ledger})
	if _, err := manager.Reserve(ReserveRequest{CreatorID: "svc", RequestID: "req", HostKind: HostKindService,
		Competition: validCompetition()}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if manager.Available() == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if manager.Available() != 2 {
		t.Fatalf("lease loss did not free capacity: available=%d", manager.Available())
	}
	// 从未开赛: 不得有任何引擎调用或结算记账
	if calls := recorder.callList(); len(calls) != 0 {
		t.Fatalf("lease loss without a match produced side effects: %v", calls)
	}
}

// --- 操作流水线 ---

func TestOperationBindingRejections(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	generation := h.generation(t)

	if _, err := h.manager.Submit(context.Background(), "missing", h.request(t)); err == nil {
		t.Fatal("unknown reservation accepted")
	} else if code, status := apiCode(t, err); code != CodeReservationNotFound || status != 404 {
		t.Fatalf("unknown reservation = %s (%d)", code, status)
	}

	wrongGeneration := h.request(t)
	wrongGeneration.Generation = "gen_01OTHERGENERATION000000000"
	if _, err := h.manager.Submit(context.Background(), h.id, wrongGeneration); err == nil {
		t.Fatal("stale generation accepted")
	} else if code, status := apiCode(t, err); code != CodeGenerationMismatch || status != 409 {
		t.Fatalf("generation binding = %s (%d)", code, status)
	}

	revoked := h.request(t)
	revoked.GrantVersion = 0
	if _, err := h.manager.Submit(context.Background(), h.id, revoked); err == nil {
		t.Fatal("revoked grant accepted")
	} else if code, status := apiCode(t, err); code != CodeGrantRevoked || status != 409 {
		t.Fatalf("grant binding = %s (%d)", code, status)
	}

	h.applyStart(t) // 先让 revision 前进
	stale := OperationRequest{OperationID: "op-stale", Generation: generation, GrantVersion: 1,
		ExpectedRevision: 0, Type: "start"}
	if _, err := h.manager.Submit(context.Background(), h.id, stale); err == nil {
		t.Fatal("stale revision accepted")
	} else {
		code, status := apiCode(t, err)
		if code != CodeRevisionStale || status != 409 {
			t.Fatalf("revision binding = %s (%d)", code, status)
		}
		if !strings.Contains(err.Error(), "expected revision 0 is below current room revision 1") {
			t.Fatalf("stale message wording: %v", err)
		}
	}

	unsupported := OperationRequest{OperationID: "op-teams", Generation: generation, GrantVersion: 1,
		ExpectedRevision: 1, Type: "setTeams", Args: json.RawMessage(`{"teams":{}}`)}
	if _, err := h.manager.Submit(context.Background(), h.id, unsupported); err == nil {
		t.Fatal("unsupported type accepted")
	} else if code, status := apiCode(t, err); code != CodeInvalidOperation || status != 400 {
		t.Fatalf("unsupported type = %s (%d)", code, status)
	}

	// 绑定失败无副作用: 被拒的操作没有回执, 引擎只被 applyStart 调用过一次
	if _, err := h.manager.Receipt(h.id, "op-stale"); err == nil {
		t.Fatal("rejected binding produced a receipt")
	}
	if _, err := h.manager.Receipt(h.id, "op-teams"); err == nil {
		t.Fatal("unsupported operation produced a receipt")
	}
	if len(h.recorder.started) != 1 {
		t.Fatalf("binding rejections reached the engine: %d starts, calls=%v", len(h.recorder.started), h.recorder.callList())
	}
}

func TestOperationAppliedAllocatesMatchIdAndRevision(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	receipt := h.applyStart(t)

	if receipt.Status != StatusApplied {
		t.Fatalf("status = %s reason=%s verdicts=%+v", receipt.Status, receipt.Reason, receipt.Verdicts)
	}
	if receipt.NewRevision != 1 {
		t.Fatalf("newRevision = %d", receipt.NewRevision)
	}
	if !strings.HasPrefix(receipt.MatchID, "m_") || len(receipt.MatchID) != len("m_")+26 {
		t.Fatalf("matchId shape: %q", receipt.MatchID)
	}
	if receipt.Generation != h.generation(t) {
		t.Fatalf("receipt generation = %q", receipt.Generation)
	}
	if !receipt.CreatedAt.Equal(h.start) {
		t.Fatalf("created_at not second-precision UTC: %s", receipt.CreatedAt)
	}
	// matchId 必须在引擎调用之前落账
	calls := h.recorder.callList()
	ledgerIndex, engineIndex := -1, -1
	for i, call := range calls {
		if call == "ledger:pending" && ledgerIndex < 0 {
			ledgerIndex = i
		}
		if call == "engine:start" {
			engineIndex = i
		}
	}
	if ledgerIndex < 0 || engineIndex < 0 || ledgerIndex > engineIndex {
		t.Fatalf("persist-before-engine order violated: %v", calls)
	}
	if len(h.recorder.started) != 1 {
		t.Fatalf("engine calls = %d", len(h.recorder.started))
	}
	spec := h.recorder.started[0]
	if spec.MatchID != receipt.MatchID || spec.ControlURL != "http://127.0.0.1:9999" ||
		spec.FixtureID != "fx_autumn_cup_r16_m03" || spec.RosterRevision != 2 || spec.MapName != "mp_drought" ||
		spec.Revision != 0 || len(spec.Starters) != 4 {
		t.Fatalf("handoff spec = %+v", spec)
	}
	// 回执 JSON 字段顺序严格 (operationId, generation, status, reason, newRevision, matchId, ...)
	body, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	for i, key := range []string{"operationId", "generation", "status", "newRevision", "matchId", "verdicts", "createdAt", "updatedAt"} {
		if idx := strings.Index(string(body), `"`+key+`"`); idx < 0 {
			t.Fatalf("receipt missing %s: %s", key, body)
		} else if i > 0 && idx < strings.Index(string(body), `"`+[]string{"operationId", "generation", "status", "newRevision", "matchId", "verdicts", "createdAt", "updatedAt"}[i-1]+`"`) {
			t.Fatalf("receipt field order broken at %s: %s", key, body)
		}
	}
	// 房间回显同步推进
	reservation, _ := h.manager.Reservation(h.id)
	if reservation.Revision == nil || *reservation.Revision != 1 {
		t.Fatalf("room revision not advanced: %v", reservation.Revision)
	}
	// bot 随开赛落位
	for _, participant := range reservation.Competition.Participants {
		if strings.HasPrefix(participant.ParticipantRef, "bot:") && !participant.Joined {
			t.Fatalf("bot participant not marked joined after start: %+v", participant)
		}
	}
}

func TestOperationIdempotentReplayAndConflict(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	first := h.applyStart(t)

	replay, err := h.manager.Submit(context.Background(), h.id, h.request(t))
	if err != nil {
		t.Fatalf("replay rejected: %v", err)
	}
	if replay.Status != first.Status || replay.MatchID != first.MatchID || replay.NewRevision != first.NewRevision {
		t.Fatalf("replay diverged: %+v vs %+v", replay, first)
	}
	if len(h.recorder.started) != 1 {
		t.Fatalf("replay re-ran the engine: %d starts", len(h.recorder.started))
	}
	// args 仅键序不同也算等价重放
	shuffled := h.request(t)
	shuffled.Args = json.RawMessage(`{ "slots" : 4,
  "map": "mp_drought" }`)
	if again, err := h.manager.Submit(context.Background(), h.id, shuffled); err != nil || again.MatchID != first.MatchID {
		t.Fatalf("whitespace/key-order replay not idempotent: %+v err=%v", again, err)
	}
	if len(h.recorder.started) != 1 {
		t.Fatalf("normalized replay re-ran the engine")
	}

	conflict := h.request(t)
	conflict.Args = json.RawMessage(`{"map":"mp_crossroads","slots":4}`)
	if _, err := h.manager.Submit(context.Background(), h.id, conflict); err == nil {
		t.Fatal("different args under the same operationId accepted")
	} else if code, status := apiCode(t, err); code != CodeOperationIdConflict || status != 409 {
		t.Fatalf("operation id reuse = %s (%d)", code, status)
	}
}

func TestOperationDenyShortCircuits(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	h.recorder.mu.Lock()
	h.recorder.policy["v1"] = []bean.PolicyCheck{
		{Plugin: "lineup-fixture", Required: true},
		{Plugin: "anti-cheat", Required: true},
	}
	h.recorder.verdicts["lineup-fixture"] = bean.OperationVerdict{Class: bean.VerdictDeny,
		Reason: "team 1 roster entry does not match the frozen draw"}
	h.recorder.mu.Unlock()

	receipt, err := h.manager.Submit(context.Background(), h.id, h.request(t))
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != StatusDenied {
		t.Fatalf("status = %s", receipt.Status)
	}
	if receipt.Reason != "team 1 roster entry does not match the frozen draw" {
		t.Fatalf("reason = %q", receipt.Reason)
	}
	if len(receipt.Verdicts) != 1 || receipt.Verdicts[0].Check != "lineup-fixture:room.operation.check@1" ||
		receipt.Verdicts[0].Result != "deny" {
		t.Fatalf("verdicts = %+v", receipt.Verdicts)
	}
	if receipt.NewRevision != 0 || receipt.MatchID == "" {
		t.Fatalf("denied receipt moved state: %+v", receipt)
	}
	if len(h.recorder.started) != 0 {
		t.Fatal("denied operation reached the engine")
	}
	for _, call := range h.recorder.callList() {
		if call == "consult:anti-cheat" {
			t.Fatal("deny must short-circuit remaining checks")
		}
	}
	if reservation, _ := h.manager.Reservation(h.id); reservation.Revision == nil || *reservation.Revision != 0 {
		t.Fatal("denied operation advanced revision")
	}
}

func TestOperationRequiredGapWaitsWithoutEngine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		class  bean.OperationVerdictClass
		result string
	}{
		{"timeout", bean.VerdictTimeout, "timeout"},
		{"unavailable", bean.VerdictUnavailable, "unavailable"},
		{"stale", bean.VerdictStale, "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.serviceReservation(t)
			h.recorder.mu.Lock()
			h.recorder.policy["v1"] = []bean.PolicyCheck{
				{Plugin: "lineup-fixture", Required: true},
				{Plugin: "anti-cheat", Required: true},
			}
			h.recorder.verdicts["lineup-fixture"] = bean.OperationVerdict{Class: tc.class, Reason: "plugin did not answer"}
			h.recorder.mu.Unlock()

			receipt, err := h.manager.Submit(context.Background(), h.id, h.request(t))
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Status != StatusWaiting {
				t.Fatalf("status = %s (%+v)", receipt.Status, receipt)
			}
			want := fmt.Sprintf("required check lineup-fixture has no verdict (%s)", tc.result)
			if receipt.Reason != want {
				t.Fatalf("reason = %q, want %q", receipt.Reason, want)
			}
			if len(receipt.Verdicts) != 2 {
				t.Fatalf("remaining checks must still be consulted once: %+v", receipt.Verdicts)
			}
			if receipt.Verdicts[0].Result != tc.result || receipt.Verdicts[1].Result != "allow" {
				t.Fatalf("verdict accounting = %+v", receipt.Verdicts)
			}
			if len(h.recorder.started) != 0 {
				t.Fatal("waiting operation touched the engine")
			}
			if receipt.MatchID == "" {
				t.Fatal("waiting start receipt must still carry the allocated match identity")
			}
			// 赛前房仍可编辑: 同 expectedRevision 换 operationId 在检查恢复后可应用
			h.recorder.mu.Lock()
			delete(h.recorder.verdicts, "lineup-fixture")
			h.recorder.mu.Unlock()
			retry := h.request(t)
			retry.OperationID = "op-start-2"
			second, err := h.manager.Submit(context.Background(), h.id, retry)
			if err != nil {
				t.Fatal(err)
			}
			if second.Status != StatusApplied || second.NewRevision != 1 {
				t.Fatalf("retry after gap = %+v", second)
			}
			if second.MatchID == receipt.MatchID {
				t.Fatal("each start attempt must own its match identity")
			}
		})
	}
}

func TestOperationSharedDeadlineExhaustedIsFailClosed(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	h.recorder.mu.Lock()
	h.recorder.budget = 20 * time.Millisecond
	h.recorder.policy["v1"] = []bean.PolicyCheck{
		{Plugin: "slow-lineup", Required: true},
		{Plugin: "anti-cheat", Required: true},
	}
	// 第一个检查吃满共享 deadline (插件侧超时), 第二个检查不得再发出请求
	h.recorder.delays["slow-lineup"] = 60 * time.Millisecond
	h.recorder.verdicts["slow-lineup"] = bean.OperationVerdict{Class: bean.VerdictTimeout, Reason: "check deadline exceeded"}
	h.recorder.mu.Unlock()

	receipt, err := h.manager.Submit(context.Background(), h.id, h.request(t))
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != StatusWaiting {
		t.Fatalf("status = %s", receipt.Status)
	}
	if receipt.Reason != "required check slow-lineup has no verdict (timeout)" {
		t.Fatalf("reason = %q", receipt.Reason)
	}
	if len(receipt.Verdicts) != 2 || receipt.Verdicts[1].Result != "timeout" {
		t.Fatalf("verdicts = %+v", receipt.Verdicts)
	}
	h.recorder.mu.Lock()
	consulted := append([]bean.OperationCheckInput(nil), h.recorder.consulted...)
	h.recorder.mu.Unlock()
	if len(consulted) != 1 {
		t.Fatalf("at-most-once violated, consulted=%d", len(consulted))
	}
	if len(h.recorder.started) != 0 {
		t.Fatal("deadline exhaustion reached the engine")
	}
}

func TestOperationConsultSeamMissingIsFailClosed(t *testing.T) {
	launch := func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
		ready(ReadyRoom{BackendID: spec.ID, ControlURL: "http://127.0.0.1:1"})
		<-ctx.Done()
		return nil
	}
	manager := NewManager(1, launch)
	t.Cleanup(manager.Stop)
	reservation, err := manager.Reserve(ReserveRequest{CreatorID: "svc", RequestID: "req", HostKind: HostKindService,
		Competition: validCompetition()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500 && reservation.State != "ready"; i++ {
		time.Sleep(2 * time.Millisecond)
		reservation, _ = manager.Reservation(reservation.ID)
	}
	receipt, err := manager.Submit(context.Background(), reservation.ID, OperationRequest{
		OperationID: "op-1", Generation: reservation.Generation, GrantVersion: 1, ExpectedRevision: 0, Type: "start"})
	if err != nil {
		t.Fatal(err)
	}
	// 无策略接线 = 无检查 = 无引擎交接接缝 → 引擎调用失败, 回执停在 waiting
	if receipt.Status == StatusApplied {
		t.Fatalf("unwired runtime applied an operation: %+v", receipt)
	}
}

func TestReceiptReadbackAndLedger(t *testing.T) {
	dir := t.TempDir()
	ledger, err := NewFileLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.manager.SetLedger(ledger)
	h.serviceReservation(t)
	applied := h.applyStart(t)

	fromMemory, err := h.manager.Receipt(h.id, applied.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if fromMemory.MatchID != applied.MatchID || fromMemory.Status != StatusApplied {
		t.Fatalf("memory readback = %+v", fromMemory)
	}
	fromLedger, err := ledger.Read(h.id, applied.OperationID)
	if err != nil || fromLedger == nil {
		t.Fatalf("ledger readback: %v %+v", err, fromLedger)
	}
	if fromLedger.MatchID != applied.MatchID || fromLedger.Status != StatusApplied {
		t.Fatalf("ledger receipt = %+v", fromLedger)
	}
	if _, err := h.manager.Receipt(h.id, "op-never"); err == nil {
		t.Fatal("unknown receipt must 404")
	} else if code, status := apiCode(t, err); code != CodeOperationNotFound || status != 404 {
		t.Fatalf("unknown receipt = %s (%d)", code, status)
	}
}

func TestLedgerFailureBlocksEngine(t *testing.T) {
	h := newHarness(t)
	h.serviceReservation(t)
	h.recorder.mu.Lock()
	h.recorder.ledgerErr = errors.New("disk full")
	h.recorder.mu.Unlock()

	_, err := h.manager.Submit(context.Background(), h.id, h.request(t))
	if err == nil {
		t.Fatal("ledger failure accepted silently")
	}
	if code, status := apiCode(t, err); code != CodeInternalError || status != 500 {
		t.Fatalf("ledger failure = %s (%d)", code, status)
	}
	if len(h.recorder.started) != 0 {
		t.Fatal("engine was called after the receipt failed to persist")
	}
}

func (h *harness) applyStart(t *testing.T) Receipt {
	t.Helper()
	receipt, err := h.manager.Submit(context.Background(), h.id, h.request(t))
	if err != nil {
		t.Fatalf("submit start: %v", err)
	}
	return receipt
}

func intPtr(value int) *int { return &value }

// TestLaunchSpecCarriesPersistentOutbox 托管子进程必须拿到位于房间临时目录
// 之外的 deliver 档 WAL 目录 (竞赛队列要活过房间回收与进程重启).
func TestLaunchSpecCarriesPersistentOutbox(t *testing.T) {
	specs := make(chan LaunchSpec, 4)
	launch := func(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
		specs <- spec
		<-ctx.Done()
		return nil
	}
	manager := NewManager(2, launch)
	t.Cleanup(manager.Stop)
	root := filepath.Join(t.TempDir(), "hosted-rooms", "plugin-outbox")
	manager.SetOutboxRoot(root)

	if _, err := manager.Reserve(ReserveRequest{CreatorID: "svc", RequestID: "req-1",
		HostKind: HostKindService, Competition: validCompetition()}); err != nil {
		t.Fatal(err)
	}
	var competition LaunchSpec
	select {
	case competition = <-specs:
	case <-time.After(5 * time.Second):
		t.Fatal("competition child never launched")
	}
	if competition.Competition == nil || competition.Generation == "" || competition.HostKind != HostKindService {
		t.Fatalf("competition launch spec incomplete: %+v", competition)
	}
	if !strings.HasPrefix(competition.OutboxDir, root+string(filepath.Separator)) ||
		!strings.HasSuffix(competition.OutboxDir, competition.ID) {
		t.Fatalf("competition child outbox not under the persistent root: %q", competition.OutboxDir)
	}

	if _, err := manager.Reserve(ReserveRequest{CreatorID: "p", RequestID: "req-2"}); err != nil {
		t.Fatal(err)
	}
	var player LaunchSpec
	select {
	case player = <-specs:
	case <-time.After(5 * time.Second):
		t.Fatal("player child never launched")
	}
	if player.Competition != nil || player.Generation != "" || player.HostKind != HostKindPlayer {
		t.Fatalf("player launch spec leaked competition fields: %+v", player)
	}
	if player.OutboxDir == competition.OutboxDir ||
		!strings.HasPrefix(player.OutboxDir, root+string(filepath.Separator)) {
		t.Fatalf("child outboxes must be per-room and persistent: %q vs %q", player.OutboxDir, competition.OutboxDir)
	}
}

func TestPlayerVisibilityRequiresActiveExactCreator(t *testing.T) {
	h := newHarness(t)
	reservation, err := h.manager.Reserve(ReserveRequest{CreatorID: "creator", RequestID: "visibility", ManagedVisibility: true})
	if err != nil || reservation.Listed == nil || *reservation.Listed {
		t.Fatalf("managed reservation did not start private: %+v %v", reservation, err)
	}
	h.id = reservation.ID
	h.waitState(t, "ready")
	reservation, err = h.manager.Reservation(h.id)
	if err != nil || reservation.Room == nil {
		t.Fatalf("reservation not ready: %+v %v", reservation, err)
	}
	generation := reservation.Room.CreatedAt
	if err := h.manager.SetListed(h.id, "creator", generation, true); err != ErrConflict {
		t.Fatalf("ready room publication returned %v", err)
	}
	if _, err := h.manager.Activate(h.id, "creator"); err != nil {
		t.Fatal(err)
	}
	if err := h.manager.SetListed(h.id, "guest", generation, true); err != ErrConflict {
		t.Fatalf("guest publication returned %v", err)
	}
	if err := h.manager.SetListed(h.id, "creator", generation.Add(time.Second), true); err != ErrConflict {
		t.Fatalf("mismatched generation returned %v", err)
	}
	for range 2 {
		if err := h.manager.SetListed(h.id, "creator", generation, true); err != nil {
			t.Fatal(err)
		}
	}
	state, err := h.manager.Reservation(h.id)
	if err != nil || state.Listed == nil || !*state.Listed || !state.Room.CreatedAt.Equal(generation) {
		t.Fatalf("publication did not preserve active generation: %+v %v", state, err)
	}
	h.manager.Close(h.id)
	if err := h.manager.SetListed(h.id, "creator", generation, true); err != ErrConflict {
		t.Fatalf("closed room publication returned %v", err)
	}
}
