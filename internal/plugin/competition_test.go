package plugin

// MC-Contract fixtures 的逐字节复现测试 (avalon-plugin-v1 v1.4.0):
// room.operation.check 请求体与 match.settled (win / unknown) 事件体必须由
// 生产 builder 原样产出 (2 空格缩进、UTF-8、结尾换行、字段顺序、stats 键序),
// 并用 fixture headers 里的时间戳与签名校验 HMAC 方案一致.
//
// fixtures 目录不在本仓库内 (属 MC-Contract), 缺失时跳过而不是失败 ——
// 与 eventcatalog_test.go 同一处理纪律.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/event"
)

// fixtureSecret fixture 的共享密钥 (原始 ASCII; 配置里写 hex)
const fixtureSecret = "fixture-secret-2026-12-16"

// fixtureTimestamp fixture headers 里的签名时间戳
const fixtureTimestamp int64 = 1797400000

// fixtureDir 定位 MC-Contract 竞赛 fixtures 目录; 找不到返回空串 (跳过)
func fixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Skip("无法定位工作目录")
	}
	for i := 0; i < 8; i++ {
		candidate := filepath.Join(dir, "MC-Contract", "docs", "api", "fixtures", "first-release-competition", "avalon-plugin")
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skip("MC-Contract fixtures 目录不存在, 跳过逐字节比对")
	return ""
}

func readFixture(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("读 fixture %s: %v", name, err)
	}
	return data
}

// fixtureHeaders fixture 的签名头
type fixtureHeaders struct {
	Timestamp string `json:"X-Avalon-Timestamp"`
	Signature string `json:"X-Avalon-Signature"`
}

// withFixtureServer 把信封的 server 段设成 fixture 里的值 (测试期)
func withFixtureServer(t *testing.T) {
	t.Helper()
	oldServer, oldCfg := global.ConfigServer, global.Config
	oldOverride := coreVersionOverride
	global.ConfigServer.ServerID = "r1-lnb"
	global.Config.ServerName = "HA Relay 1"
	coreVersionOverride = "1.14.0"
	t.Cleanup(func() {
		global.ConfigServer, global.Config = oldServer, oldCfg
		coreVersionOverride = oldOverride
	})
}

// assertFixtureSignature 按 fixture 头校验请求/应答签名
func assertFixtureSignature(t *testing.T, dir, name string, body []byte) {
	t.Helper()
	var headers fixtureHeaders
	if err := json.Unmarshal(readFixture(t, dir, name), &headers); err != nil {
		t.Fatalf("解析 %s: %v", name, err)
	}
	ts, err := strconv.ParseInt(headers.Timestamp, 10, 64)
	if err != nil {
		t.Fatalf("时间戳格式: %v", err)
	}
	got := signBody([]byte(fixtureSecret), ts, body)
	if got != headers.Signature {
		t.Errorf("签名不符: got %s want %s", got, headers.Signature)
	}
}

func mustTime(t *testing.T, layout string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, layout)
	if err != nil {
		t.Fatalf("时间解析 %q: %v", layout, err)
	}
	return parsed
}

func intPtr(v int) *int { return &v }

// TestRoomOperationCheckFixtureBytes room.operation.check 请求体逐字节复现
func TestRoomOperationCheckFixtureBytes(t *testing.T) {
	dir := fixtureDir(t)
	withFixtureServer(t)

	in := bean.OperationCheckInput{
		RoomCode:    "K7QX2M",
		Generation:  "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM",
		Revision:    14,
		OperationID: "op_01HZXA3Q7WE0start0001",
		OpType:      "start",
		Args:        []byte(`{"map":"mp_drought","slots":4}`),
		Fixture: &bean.HostedCompetition{
			FixtureID:      "fx_autumn_cup_r16_m03",
			RosterRevision: 2,
			Participants: []bean.HostedCompetitionParticipant{
				{ParticipantRef: "ha:10001", Name: "-lnb-", Team: 0, Seat: intPtr(0)},
				{ParticipantRef: "ha:10042", Name: "Mirror", Team: 0, Seat: intPtr(1)},
				{ParticipantRef: "ha:10107", Name: "Kestrel", Team: 1, Seat: intPtr(0)},
				{ParticipantRef: "bot:ai-kira", Name: "AI Kira", Team: 1, Seat: intPtr(1), Bot: true},
			},
		},
	}

	eventID, body, err := operationCheckBodyFor(in, "evt_01JZQ9K7W3T5V8XN2B4CFGHJP1", mustTime(t, "2026-12-16T09:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if eventID != "evt_01JZQ9K7W3T5V8XN2B4CFGHJP1" {
		t.Errorf("eventID = %s", eventID)
	}
	want := readFixture(t, dir, "room-op-check.request.json")
	if string(body) != string(want) {
		t.Errorf("请求体与 fixture 不符:\n--- got ---\n%s\n--- want ---\n%s", body, want)
	}
	assertFixtureSignature(t, dir, "room-op-check.request.headers.json", body)
}

// TestRoomOperationCheckSeatNullEmitted seat 为 null 时仍序列化出 "seat": null
// (契约 ParticipantSeat 允许 null, fixture 全为非 null, 这里守住缺省不脱字段)
func TestRoomOperationCheckSeatNullEmitted(t *testing.T) {
	in := bean.OperationCheckInput{
		RoomCode:    "K7QX2M",
		Generation:  "gen_x",
		Revision:    1,
		OperationID: "op_1",
		OpType:      "start",
		Fixture: &bean.HostedCompetition{
			Participants: []bean.HostedCompetitionParticipant{
				{ParticipantRef: "ha:1", Name: "a", Team: 0, Seat: nil},
			},
		},
	}
	_, body, err := operationCheckBodyFor(in, "evt_x", time.Unix(fixtureTimestamp, 0))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	operation := decoded["operation"].(map[string]any)
	fixture := operation["fixture"].(map[string]any)
	participants := fixture["participants"].([]any)
	entry := participants[0].(map[string]any)
	if _, ok := entry["seat"]; !ok {
		t.Errorf("seat 字段被丢弃: %v", entry)
	}
	if entry["seat"] != nil {
		t.Errorf("seat = %v, 期望 null", entry["seat"])
	}
}

// TestMatchSettledWinFixtureBytes win 结算事件逐字节复现 fixture
func TestMatchSettledWinFixtureBytes(t *testing.T) {
	dir := fixtureDir(t)
	withFixtureServer(t)

	st := &HostedMatchState{
		RoomCode:       "K7QX2M",
		Generation:     "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM",
		FixtureID:      "fx_autumn_cup_r16_m03",
		RosterRevision: 2,
		MatchID:        "m_01JZQ9K7W3T5V8XN2B4CFGHJP3",
		Revision:       15,
		MapName:        "mp_drought",
		StartedAt:      mustTime(t, "2026-12-16T09:05:00Z"),
		endAt:          mustTime(t, "2026-12-16T09:42:03Z"),
		Starters: []MatchSettledParticipant{
			{ParticipantRef: "ha:10001", Name: "-lnb-", Team: 0, Seat: intPtr(0)},
			{ParticipantRef: "ha:10042", Name: "Mirror", Team: 0, Seat: intPtr(1)},
			{ParticipantRef: "ha:10107", Name: "Kestrel", Team: 1, Seat: intPtr(0)},
			{ParticipantRef: "bot:ai-kira", Name: "AI Kira", Team: 1, Seat: intPtr(1), Bot: true},
		},
	}
	data := &event.GameOverData{
		GameTime:      2223,
		AllPlayerList: []string{"-lnb-", "Mirror", "Kestrel", "AI Kira"},
		WinPlayerList: []string{"-lnb-", "Mirror"},
		MapName:       "mp_drought",
		PlayerData: map[string]map[string]int{
			"-lnb-":   {"kills": 18, "deaths": 7, "objectives": 3},
			"Mirror":  {"kills": 11, "deaths": 9, "objectives": 5},
			"Kestrel": {"kills": 14, "deaths": 12, "objectives": 1},
			"AI Kira": {"kills": 8, "deaths": 15, "objectives": 2},
		},
	}

	payload, ok := st.buildPayload(data)
	if !ok {
		t.Fatal("首次结算应成功占位")
	}
	body, err := prettyEventBody(buildMatchSettledEvent(st, payload, "evt_01JZQ9K7W3T5V8XN2B4CFGHJP2", mustTime(t, "2026-12-16T09:42:10Z")))
	if err != nil {
		t.Fatal(err)
	}
	want := readFixture(t, dir, "match-settled.win.json")
	if body != string(want) {
		t.Errorf("match.settled(win) 与 fixture 不符:\n--- got ---\n%s\n--- want ---\n%s", body, want)
	}
	assertFixtureSignature(t, dir, "match-settled.win.headers.json", []byte(body))
}

// TestMatchSettledUnknownFixtureBytes forced_end → outcome=unknown 逐字节复现
func TestMatchSettledUnknownFixtureBytes(t *testing.T) {
	dir := fixtureDir(t)
	withFixtureServer(t)

	st := &HostedMatchState{
		RoomCode:       "K7QX2M",
		Generation:     "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM",
		FixtureID:      "fx_autumn_cup_r16_m07",
		RosterRevision: 1,
		MatchID:        "m_01JZQ9K7W3T5V8XN2B4CFGHJP5",
		Revision:       17,
		MapName:        "mp_crossroads",
		StartedAt:      mustTime(t, "2026-12-16T10:01:00Z"),
		outcome:        "forced_end",
		endAt:          mustTime(t, "2026-12-16T10:12:40Z"),
		Starters: []MatchSettledParticipant{
			{ParticipantRef: "ha:10001", Name: "-lnb-", Team: 0, Seat: intPtr(0)},
			{ParticipantRef: "ha:10107", Name: "Kestrel", Team: 1, Seat: intPtr(0)},
		},
	}

	payload, ok := st.buildPayload(nil)
	if !ok {
		t.Fatal("首次结算应成功占位")
	}
	if payload.Outcome != "unknown" || payload.TerminalReason != "forced_end" {
		t.Errorf("outcome/terminalReason = %s/%s", payload.Outcome, payload.TerminalReason)
	}
	if payload.DurationSec != 0 || payload.Stats != nil {
		t.Errorf("forced_end 不应带 durationSec/stats: %+v", payload)
	}
	body, err := prettyEventBody(buildMatchSettledEvent(st, payload, "evt_01JZQ9K7W3T5V8XN2B4CFGHJP4", mustTime(t, "2026-12-16T10:12:44Z")))
	if err != nil {
		t.Fatal(err)
	}
	want := readFixture(t, dir, "match-settled.unknown.json")
	if body != string(want) {
		t.Errorf("match.settled(unknown) 与 fixture 不符:\n--- got ---\n%s\n--- want ---\n%s", body, want)
	}
	assertFixtureSignature(t, dir, "match-settled.unknown.headers.json", []byte(body))
}

// TestMatchSettledOutcomeMapping win/draw/abandoned/engine-uncertain 的分类
func TestMatchSettledOutcomeMapping(t *testing.T) {
	starters := []MatchSettledParticipant{
		{ParticipantRef: "ha:1", Name: "A", Team: 0, Seat: intPtr(0)},
		{ParticipantRef: "ha:2", Name: "B", Team: 1, Seat: intPtr(0)},
	}
	newState := func() *HostedMatchState {
		return &HostedMatchState{RoomCode: "C", Generation: "g", MatchID: "m_1", Starters: starters,
			StartedAt: time.Unix(fixtureTimestamp, 0)}
	}

	cases := []struct {
		name         string
		outcome      string
		data         *event.GameOverData
		wantOutcome  string
		wantTerminal string
		wantWinners  []string
	}{
		{"部分胜者=win", "", &event.GameOverData{AllPlayerList: []string{"A", "B"}, WinPlayerList: []string{"A"}},
			"win", "completed", []string{"ha:1"}},
		{"空胜者=draw", "", &event.GameOverData{AllPlayerList: []string{"A", "B"}, WinPlayerList: nil},
			"draw", "completed", []string{}},
		{"全员胜者=draw", "", &event.GameOverData{AllPlayerList: []string{"A", "B"}, WinPlayerList: []string{"A", "B"}},
			"draw", "completed", []string{}},
		{"无 data=unknown", "", nil, "unknown", "engine_settlement_unavailable", []string{}},
		{"关闭=abandoned", "abandoned", nil, "abandoned", "room_closed", []string{}},
		{"强制结束=unknown", "forced_end", &event.GameOverData{AllPlayerList: []string{"A", "B"}, WinPlayerList: []string{"A"}},
			"unknown", "forced_end", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newState()
			st.outcome = tc.outcome
			payload, ok := st.buildPayload(tc.data)
			if !ok {
				t.Fatal("buildPayload 失败")
			}
			if payload.Outcome != tc.wantOutcome || payload.TerminalReason != tc.wantTerminal {
				t.Errorf("outcome=%s terminal=%s, 期望 %s/%s", payload.Outcome, payload.TerminalReason, tc.wantOutcome, tc.wantTerminal)
			}
			if len(payload.WinnerParticipantRefs) != len(tc.wantWinners) {
				t.Errorf("winners = %v, 期望 %v", payload.WinnerParticipantRefs, tc.wantWinners)
			}
			for i, ref := range tc.wantWinners {
				if payload.WinnerParticipantRefs[i] != ref {
					t.Errorf("winners[%d] = %s, 期望 %s", i, payload.WinnerParticipantRefs[i], ref)
				}
			}
			if _, again := st.buildPayload(tc.data); again {
				t.Error("重复结算必须被拒 (一发语义)")
			}
		})
	}
}

// TestClassifyCheckVerdictStale verdict 回显绑定不符 → stale 并被丢弃
func TestClassifyCheckVerdictStale(t *testing.T) {
	in := bean.OperationCheckInput{Generation: "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM", Revision: 14}
	allow := bean.OperationVerdict{Class: bean.VerdictAllow, CheckedGeneration: in.Generation, CheckedRevision: 13}
	if got := classifyCheckVerdict(allow, in); got.Class != bean.VerdictStale {
		t.Errorf("revision 不符应判 stale, got %v", got.Class)
	}
	wrongGen := bean.OperationVerdict{Class: bean.VerdictDeny, CheckedGeneration: "other", CheckedRevision: 14, Reason: "x"}
	if got := classifyCheckVerdict(wrongGen, in); got.Class != bean.VerdictStale {
		t.Errorf("generation 不符应判 stale, got %v", got.Class)
	}
	matched := bean.OperationVerdict{Class: bean.VerdictAllow, CheckedGeneration: in.Generation, CheckedRevision: in.Revision}
	if got := classifyCheckVerdict(matched, in); got.Class != bean.VerdictAllow {
		t.Errorf("绑定一致应保持 allow, got %v", got.Class)
	}
	timeout := bean.OperationVerdict{Class: bean.VerdictTimeout}
	if got := classifyCheckVerdict(timeout, in); got.Class != bean.VerdictTimeout {
		t.Errorf("timeout 不参与绑定比对, got %v", got.Class)
	}
}

// TestParseFixtureVerdicts fixture 的 allow/deny/stale 应答解析分类
func TestParseFixtureVerdicts(t *testing.T) {
	dir := fixtureDir(t)
	in := bean.OperationCheckInput{Generation: "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM", Revision: 14}

	cases := []struct {
		file        string
		headersFile string
		want        bean.OperationVerdictClass
	}{
		{"room-op-check.verdict-allow.json", "room-op-check.verdict-allow.headers.json", bean.VerdictAllow},
		{"room-op-check.verdict-deny.json", "room-op-check.verdict-deny.headers.json", bean.VerdictDeny},
		{"room-op-check.verdict-stale.json", "room-op-check.verdict-stale.headers.json", bean.VerdictStale},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			body := readFixture(t, dir, tc.file)
			assertFixtureSignature(t, dir, tc.headersFile, body)
			verdict, err := parseCheckVerdict(body)
			if err != nil {
				t.Fatalf("应答解析: %v", err)
			}
			if got := classifyCheckVerdict(verdict, in); got.Class != tc.want {
				t.Errorf("分类 = %v, 期望 %v", got.Class, tc.want)
			}
			if tc.want == bean.VerdictDeny && verdict.Reason != "team 1 roster entry does not match the frozen draw" {
				t.Errorf("deny reason = %q", verdict.Reason)
			}
		})
	}
}
