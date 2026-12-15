package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/hosted"
	"github.com/CoreMatch/Avalon/internal/plugin"
)

// competitionRouter 造一个已接线流水线接缝的托管管理器 + 控制路由
// (gateway 不依赖 plugin 运行时, 接缝全部由测试替身提供).
func competitionRouter(t *testing.T, verdict bean.OperationVerdict, startErr error) (*hosted.Manager, http.Handler) {
	t.Helper()
	launch := func(ctx context.Context, spec hosted.LaunchSpec, ready func(hosted.ReadyRoom)) error {
		ready(hosted.ReadyRoom{BackendID: spec.ID, RoomCode: spec.ID, GameAddress: "127.0.0.1:7777",
			ControlURL: "http://127.0.0.1:9"})
		<-ctx.Done()
		return nil
	}
	manager := hosted.NewManager(2, launch)
	t.Cleanup(manager.Stop)
	manager.SetOperationHooks(hosted.OperationHooks{
		Consult: func(_ context.Context, in bean.OperationCheckInput) (string, bean.OperationVerdict) {
			return in.PluginSelector + ":room.operation.check@1", verdict
		},
		Policy: func(_ string) []bean.PolicyCheck {
			return []bean.PolicyCheck{{Plugin: "lineup-fixture", Required: true}}
		},
		Budget: func() time.Duration { return 100 * time.Millisecond },
		Start:  func(_ context.Context, _ hosted.StartSpec) error { return startErr },
	})
	g := &Gateway{cfg: Config{HostedRooms: manager}}
	return manager, g.controlRouter()
}

// call 走一次控制面请求并断言状态码
func call(t *testing.T, router http.Handler, method, path, body string, expected int) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
	if response.Code != expected {
		t.Fatalf("%s %s returned %d, want %d: %s", method, path, response.Code, expected, response.Body)
	}
	return response
}

const competitionCreate = `{"creatorId":"svc","requestId":"req-1","hostKind":"service","competition":{` +
	`"fixtureId":"fx_autumn_cup_r16_m03","rosterRevision":2,"policyVersion":"v1","maxPlayers":4,"participants":[` +
	`{"participantRef":"ha:10001","name":"lnb","accountRef":"ha:10001","team":0,"seat":0},` +
	`{"participantRef":"bot:ai-kira","name":"AI Kira","team":1,"seat":1,"bot":true}]}}`

// createReady 预留一个竞赛托管房并等到 ready, 返回 GET 回显
func createReady(t *testing.T, router http.Handler) hosted.Reservation {
	t.Helper()
	response := call(t, router, http.MethodPost, "/v1/hosted-rooms", competitionCreate, http.StatusAccepted)
	var reservation hosted.Reservation
	if err := json.Unmarshal(response.Body.Bytes(), &reservation); err != nil {
		t.Fatalf("decode reservation: %v (%s)", err, response.Body)
	}
	if reservation.HostKind != hosted.HostKindService || !strings.HasPrefix(reservation.Generation, "gen_") ||
		reservation.Competition == nil || reservation.Competition.FixtureID != "fx_autumn_cup_r16_m03" ||
		reservation.ExpiresAt == nil {
		t.Fatalf("competition echo missing from create: %s", response.Body)
	}
	for i := 0; i < 500; i++ {
		echo := call(t, router, http.MethodGet, "/v1/hosted-rooms/"+reservation.ID, "", http.StatusOK)
		if err := json.Unmarshal(echo.Body.Bytes(), &reservation); err != nil {
			t.Fatal(err)
		}
		if reservation.State == "ready" {
			return reservation
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("competition room never became ready: %+v", reservation)
	return reservation
}

func TestHostedCompetitionOperationRoutes(t *testing.T) {
	manager, router := competitionRouter(t, bean.OperationVerdict{Class: bean.VerdictAllow}, nil)
	reservation := createReady(t, router)
	base := "/v1/hosted-rooms/" + reservation.ID

	// 名单非法 → 400 INVALID_PARTICIPANTS, 走契约信封且不占容量
	bad := call(t, router, http.MethodPost, "/v1/hosted-rooms",
		`{"creatorId":"svc2","requestId":"req-2","hostKind":"service","competition":{`+
			`"fixtureId":"fx","rosterRevision":1,"policyVersion":"v1","participants":[`+
			`{"participantRef":"ha:1","name":"a"},{"participantRef":"ha:1","name":"b","seat":1}]}}`,
		http.StatusBadRequest)
	if !strings.Contains(bad.Body.String(), `"code":"INVALID_PARTICIPANTS"`) ||
		!strings.Contains(bad.Body.String(), `"message":"`) {
		t.Fatalf("roster error envelope: %s", bad.Body.String())
	}
	if available := call(t, router, http.MethodGet, "/v1/hosted-rooms", "", http.StatusOK); !strings.Contains(available.Body.String(), `"available":1`) {
		t.Fatalf("rejected create consumed capacity: %s", available.Body.String())
	}

	// 提交 start 操作 → 202 回执
	startBody := `{"operationId":"op-start-1","generation":"` + reservation.Generation +
		`","grantVersion":1,"expectedRevision":0,"type":"start","args":{"map":"mp_drought","slots":4}}`
	accepted := call(t, router, http.MethodPost, base+"/operations", startBody, http.StatusAccepted)
	receiptJSON := accepted.Body.String()
	var receipt hosted.Receipt
	if err := json.Unmarshal([]byte(receiptJSON), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Status != hosted.StatusApplied || receipt.NewRevision != 1 ||
		!strings.HasPrefix(receipt.MatchID, "m_") || receipt.Generation != reservation.Generation {
		t.Fatalf("applied receipt = %s", receiptJSON)
	}
	// 回执字段顺序即契约顺序
	last := -1
	for _, key := range []string{"operationId", "generation", "status", "newRevision", "matchId", "verdicts", "createdAt", "updatedAt"} {
		idx := strings.Index(receiptJSON, `"`+key+`"`)
		if idx < 0 || idx < last {
			t.Fatalf("receipt field order broken at %s: %s", key, receiptJSON)
		}
		last = idx
	}
	if !strings.Contains(receiptJSON, `"check":"lineup-fixture:room.operation.check@1"`) ||
		!strings.Contains(receiptJSON, `"result":"allow"`) {
		t.Fatalf("verdict accounting: %s", receiptJSON)
	}
	if receipt.CreatedAt.Nanosecond() != 0 || receipt.UpdatedAt.Nanosecond() != 0 ||
		receipt.CreatedAt.Location() != time.UTC {
		t.Fatalf("receipt timestamps not second-precision UTC: %s", receiptJSON)
	}
	// 房间回显同步推进: revision + bot 落位
	echo := call(t, router, http.MethodGet, base, "", http.StatusOK)
	if !strings.Contains(echo.Body.String(), `"revision":1`) || !strings.Contains(echo.Body.String(), `"joined":true`) {
		t.Fatalf("room echo after start: %s", echo.Body.String())
	}

	// GET 回执 = 不确定结果的唯一裁决口: 原样回读
	readback := call(t, router, http.MethodGet, base+"/operations/op-start-1", "", http.StatusOK)
	if readback.Body.String() != receiptJSON {
		t.Fatalf("receipt readback diverged:\n%s\n%s", readback.Body.String(), receiptJSON)
	}
	missing := call(t, router, http.MethodGet, base+"/operations/op-never", "", http.StatusNotFound)
	if !strings.Contains(missing.Body.String(), `"code":"OPERATION_NOT_FOUND"`) {
		t.Fatalf("unknown receipt envelope: %s", missing.Body.String())
	}

	// 同 operationId 换内容 → 409 OPERATION_ID_CONFLICT
	conflict := call(t, router, http.MethodPost, base+"/operations",
		`{"operationId":"op-start-1","generation":"`+reservation.Generation+
			`","grantVersion":1,"expectedRevision":1,"type":"start","args":{"map":"mp_crossroads"}}`,
		http.StatusConflict)
	if !strings.Contains(conflict.Body.String(), `"code":"OPERATION_ID_CONFLICT"`) {
		t.Fatalf("reuse envelope: %s", conflict.Body.String())
	}
	// generation 不符 → 409 GENERATION_MISMATCH
	stale := call(t, router, http.MethodPost, base+"/operations",
		`{"operationId":"op-other","generation":"gen_000000000000000000000000ab",`+
			`"grantVersion":1,"expectedRevision":1,"type":"start"}`, http.StatusConflict)
	if !strings.Contains(stale.Body.String(), `"code":"GENERATION_MISMATCH"`) {
		t.Fatalf("generation envelope: %s", stale.Body.String())
	}
	// expectedRevision 落后 → 409 REVISION_STALE (措辞含当前版本)
	revisionStale := call(t, router, http.MethodPost, base+"/operations",
		`{"operationId":"op-stale","generation":"`+reservation.Generation+
			`","grantVersion":1,"expectedRevision":0,"type":"start"}`, http.StatusConflict)
	if !strings.Contains(revisionStale.Body.String(), `"code":"REVISION_STALE"`) ||
		!strings.Contains(revisionStale.Body.String(), "expected revision 0 is below current room revision 1") {
		t.Fatalf("revision envelope: %s", revisionStale.Body.String())
	}
	// 未知预留 → 404 RESERVATION_NOT_FOUND
	unknown := call(t, router, http.MethodPost, "/v1/hosted-rooms/missing/operations",
		`{"operationId":"op-x","generation":"gen_x","grantVersion":1,"expectedRevision":0,"type":"start"}`,
		http.StatusNotFound)
	if !strings.Contains(unknown.Body.String(), `"code":"RESERVATION_NOT_FOUND"`) {
		t.Fatalf("unknown reservation envelope: %s", unknown.Body.String())
	}
	// 未落地类型 → 400 INVALID_OPERATION
	unsupported := call(t, router, http.MethodPost, base+"/operations",
		`{"operationId":"op-teams","generation":"`+reservation.Generation+
			`","grantVersion":1,"expectedRevision":1,"type":"setTeams","args":{"teams":{}}}`,
		http.StatusBadRequest)
	if !strings.Contains(unsupported.Body.String(), `"code":"INVALID_OPERATION"`) {
		t.Fatalf("unsupported type envelope: %s", unsupported.Body.String())
	}
	// 绑定拒绝无副作用: 没有为被拒操作生成回执
	call(t, router, http.MethodGet, base+"/operations/op-stale", "", http.StatusNotFound)

	// 续租: 正确 grant → 200 renewsUntil; 低 grant → 409 GRANT_REVOKED
	renewed := call(t, router, http.MethodPost, base+"/renew", `{"grantVersion":1,"leaseSeconds":120}`, http.StatusOK)
	var payload struct {
		RenewsUntil string `json:"renewsUntil"`
	}
	if err := json.Unmarshal(renewed.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	deadline, err := time.Parse(time.RFC3339, payload.RenewsUntil)
	if err != nil {
		t.Fatalf("renewsUntil not RFC3339: %s (%v)", payload.RenewsUntil, err)
	}
	if !strings.HasSuffix(payload.RenewsUntil, "Z") {
		t.Fatalf("renewsUntil must be UTC: %s", payload.RenewsUntil)
	}
	if remaining := time.Until(deadline); remaining < 100*time.Second || remaining > 121*time.Second {
		t.Fatalf("renewed lease = %v", remaining)
	}
	revoked := call(t, router, http.MethodPost, base+"/renew", `{"grantVersion":0}`, http.StatusConflict)
	if !strings.Contains(revoked.Body.String(), `"code":"GRANT_REVOKED"`) {
		t.Fatalf("renew grant envelope: %s", revoked.Body.String())
	}

	// 玩家托管房回显仍与 v1.10 同形
	player := call(t, router, http.MethodPost, "/v1/hosted-rooms", `{"creatorId":"p","requestId":"p-1"}`, http.StatusAccepted)
	if strings.Contains(player.Body.String(), "hostKind") || strings.Contains(player.Body.String(), "generation") ||
		strings.Contains(player.Body.String(), "competition") {
		t.Fatalf("player room leaked v1.11 fields: %s", player.Body.String())
	}
	if manager.Available() != 0 {
		t.Fatalf("capacity accounting: available=%d", manager.Available())
	}
}

func TestHostedOperationFailClosedReceipts(t *testing.T) {
	t.Run("required check timeout", func(t *testing.T) {
		_, router := competitionRouter(t, bean.OperationVerdict{Class: bean.VerdictTimeout, Reason: "plugin did not answer"}, nil)
		reservation := createReady(t, router)
		body := `{"operationId":"op-start-1","generation":"` + reservation.Generation +
			`","grantVersion":1,"expectedRevision":0,"type":"start"}`
		accepted := call(t, router, http.MethodPost, "/v1/hosted-rooms/"+reservation.ID+"/operations", body, http.StatusAccepted)
		out := accepted.Body.String()
		if !strings.Contains(out, `"status":"waiting"`) ||
			!strings.Contains(out, `"reason":"required check lineup-fixture has no verdict (timeout)"`) {
			t.Fatalf("waiting receipt: %s", out)
		}
		if strings.Contains(out, `"newRevision"`) {
			t.Fatalf("waiting receipt moved revision: %s", out)
		}
		if !strings.Contains(out, `"matchId":"m_`) {
			t.Fatalf("waiting start receipt must carry the match identity: %s", out)
		}
	})
	t.Run("explicit deny", func(t *testing.T) {
		_, router := competitionRouter(t, bean.OperationVerdict{Class: bean.VerdictDeny,
			Reason: "team 1 roster entry does not match the frozen draw"}, nil)
		reservation := createReady(t, router)
		body := `{"operationId":"op-start-1","generation":"` + reservation.Generation +
			`","grantVersion":1,"expectedRevision":0,"type":"start"}`
		accepted := call(t, router, http.MethodPost, "/v1/hosted-rooms/"+reservation.ID+"/operations", body, http.StatusAccepted)
		out := accepted.Body.String()
		if !strings.Contains(out, `"status":"denied"`) ||
			!strings.Contains(out, `"reason":"team 1 roster entry does not match the frozen draw"`) ||
			!strings.Contains(out, `"result":"deny"`) {
			t.Fatalf("denied receipt: %s", out)
		}
		echo := call(t, router, http.MethodGet, "/v1/hosted-rooms/"+reservation.ID, "", http.StatusOK)
		if !strings.Contains(echo.Body.String(), `"revision":0`) {
			t.Fatalf("denied operation advanced the room: %s", echo.Body.String())
		}
	})
	t.Run("engine transition failed", func(t *testing.T) {
		_, router := competitionRouter(t, bean.OperationVerdict{Class: bean.VerdictAllow}, errors.New("handoff refused"))
		reservation := createReady(t, router)
		body := `{"operationId":"op-start-1","generation":"` + reservation.Generation +
			`","grantVersion":1,"expectedRevision":0,"type":"start"}`
		accepted := call(t, router, http.MethodPost, "/v1/hosted-rooms/"+reservation.ID+"/operations", body, http.StatusAccepted)
		out := accepted.Body.String()
		if !strings.Contains(out, `"status":"waiting"`) ||
			!strings.Contains(out, `"reason":"engine transition failed: handoff refused"`) {
			t.Fatalf("engine failure receipt: %s", out)
		}
		// matchId 已落账: 控制面可据此判断比赛身份归属
		if !strings.Contains(out, `"matchId":"m_`) {
			t.Fatalf("uncertain start lost its match identity: %s", out)
		}
	})
}

// TestHostedMatchStartGuards 子进程侧开赛交接的前置校验: 校验失败绝不落盘、
// 绝不绑定比赛身份、绝不开局.
func TestHostedMatchStartGuards(t *testing.T) {
	prior := global.Config
	t.Cleanup(func() { global.Config = prior })
	global.Config = bean.NewCoreConfig()
	global.Config.CascadeHostedCompetition = nil

	g := &Gateway{cfg: Config{BackendID: "room-hosted", RoomCode: "room-hosted"}}
	router := g.controlRouter()
	spec := `{"reservationId":"room-hosted","generation":"gen_real","matchId":"m_1","revision":0}`
	const path = "/v1/hosted-rooms/room-hosted/match/start"

	// 非竞赛子进程 → 404
	missing := call(t, router, http.MethodPost, path, spec, http.StatusNotFound)
	if !strings.Contains(missing.Body.String(), `"code":"ROOM_NOT_FOUND"`) {
		t.Fatalf("non-competition child answer: %s", missing.Body.String())
	}

	global.Config.CascadeHostedCompetition = &bean.HostedCompetition{
		FixtureID: "fx", RosterRevision: 1, PolicyVersion: "v1", Generation: "gen_real",
		Participants: []bean.HostedCompetitionParticipant{{ParticipantRef: "ha:1", Name: "a"}}}

	wrongID := call(t, router, http.MethodPost, "/v1/hosted-rooms/someone-else/match/start", spec, http.StatusNotFound)
	if !strings.Contains(wrongID.Body.String(), `"code":"ROOM_NOT_FOUND"`) {
		t.Fatalf("foreign reservation answer: %s", wrongID.Body.String())
	}
	noMatch := call(t, router, http.MethodPost, path, `{"generation":"gen_real","revision":0}`, http.StatusBadRequest)
	if !strings.Contains(noMatch.Body.String(), `"code":"INVALID_REQUEST"`) {
		t.Fatalf("missing matchId answer: %s", noMatch.Body.String())
	}
	staleGeneration := call(t, router, http.MethodPost, path, `{"generation":"gen_old","matchId":"m_1","revision":0}`,
		http.StatusConflict)
	if !strings.Contains(staleGeneration.Body.String(), `"code":"ROOM_CONFLICT"`) {
		t.Fatalf("stale generation answer: %s", staleGeneration.Body.String())
	}
	// 绑定校验通过后才要求插件事件运行时 (无 hub = 503, 引擎未被触碰)
	if plugin.Default() == nil {
		notReady := call(t, router, http.MethodPost, path, spec, http.StatusServiceUnavailable)
		if !strings.Contains(notReady.Body.String(), `"code":"BACKEND_NOT_READY"`) {
			t.Fatalf("no plugin runtime answer: %s", notReady.Body.String())
		}
	}
}
