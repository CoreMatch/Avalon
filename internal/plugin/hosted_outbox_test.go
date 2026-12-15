package plugin

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/util/systemprops"
)

// setOutboxOverride 把 deliver 档 WAL 目录指到别处 (模拟托管子进程被注入
// -Davalonhelper.pluginOutbox); 返回恢复函数.
func setOutboxOverride(t *testing.T, dir string) func() {
	t.Helper()
	const key = "avalonhelper.pluginOutbox"
	prior, had := systemprops.Get(key)
	if dir == "" {
		systemprops.Set(key, "")
	} else {
		systemprops.Set(key, dir)
	}
	return func() {
		if had {
			systemprops.Set(key, prior)
		} else {
			systemprops.Set(key, "")
		}
	}
}

// hostedState 一条已开赛竞赛托管房的最小快照
func hostedState() *HostedMatchState {
	return &HostedMatchState{
		RoomCode:       "room-1",
		Generation:     "gen_01TESTGENERATION0000000000",
		FixtureID:      "fx_autumn_cup_r16_m03",
		RosterRevision: 2,
		MatchID:        "m_01TESTMATCH000000000000000",
		Revision:       1,
		MapName:        "mp_drought",
		StartedAt:      time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC),
		Starters: []MatchSettledParticipant{
			{ParticipantRef: "ha:10001", Name: "lnb", Team: 0, Seat: intPtr(0)},
			{ParticipantRef: "bot:ai-kira", Name: "AI Kira", Team: 1, Seat: intPtr(1), Bot: true},
		},
	}
}

func TestResolveOutboxFilePrecedence(t *testing.T) {
	base := isolateBase(t)
	restore := setOutboxOverride(t, "")
	t.Cleanup(restore)
	name := outboxFileName("hosted") + ".jsonl"

	// 缺省: basePath 下的长寿命目录
	got := resolveOutboxFile("", "hosted")
	if want := filepath.Join(base, "data", "plugins", "outbox", name); got.Path != want {
		t.Fatalf("default outbox path = %s, want %s", got.Path, want)
	}

	// Config.OutboxDir: 相对路径按 basePath 解析, 绝对路径直接用
	relative := resolveOutboxFile(filepath.Join("nested", "wal"), "hosted")
	if want := filepath.Join(base, "nested", "wal", name); relative.Path != want {
		t.Fatalf("relative OutboxDir = %s, want %s", relative.Path, want)
	}
	absolute := t.TempDir()
	if got := resolveOutboxFile(absolute, "hosted").Path; got != filepath.Join(absolute, name) {
		t.Fatalf("absolute OutboxDir = %s", got)
	}

	// 系统属性/环境变量优先级最高 (托管子进程注入点)
	override := t.TempDir()
	setOutboxOverride(t, override)
	got = resolveOutboxFile(filepath.Join(base, "ignored"), "hosted")
	if want := filepath.Join(override, name); got.Path != want {
		t.Fatalf("override outbox path = %s, want %s", got.Path, want)
	}
	setOutboxOverride(t, "")
}

// TestMatchSettledWALSurvivesRestart deliver 档 WAL 必须活在子进程临时
// 目录之外: 第一代进程"入队后未及 ack"即退出, 第二代重新载入同一目录后
// 必须以同一 eventId 重放, ack 后才从 WAL 移除.
func TestMatchSettledWALSurvivesRestart(t *testing.T) {
	isolateBase(t)
	outbox := filepath.Join(t.TempDir(), "persistent")
	t.Cleanup(setOutboxOverride(t, outbox))

	failing := newFakePlugin(t)
	failing.setManifest(v2TestManifest(), nil)
	failing.setHandler(EventMatchSettled, func([]byte) (int, []byte) {
		return http.StatusInternalServerError, []byte(`{}`)
	})
	writePluginsJSON(t, configWith(entryFor("hosted", failing, hex.EncodeToString(failing.secret))))

	hub1, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "first generation ready", func() bool { return hub1.Status()[0].Ready })
	hub1.BindHostedMatch(hostedState())
	if !hub1.SettleHostedMatchFromGameOver(nil) {
		hub1.Close()
		t.Fatal("match.settled must ack once its WAL record is durable")
	}
	waitFor(t, 5*time.Second, "settled delivery attempted", func() bool {
		return len(failing.requestsOf("/v1/events/match.settled")) > 0
	})

	wal := resolveOutboxFile("", "hosted")
	if !strings.HasPrefix(wal.Path, outbox+string(filepath.Separator)) {
		t.Fatalf("WAL escaped the persistent dir: %s", wal.Path)
	}
	queued := walRecords(t, wal.Path)
	if len(queued) != 1 || queued[0].Event != EventMatchSettled {
		hub1.Close()
		t.Fatalf("WAL must hold exactly one settled record, got %d", len(queued))
	}
	hub1.Close()

	// 第二代 (同目录, 插件端点恢复可用): 重放同 eventId, ack 后清空 WAL
	healthy := newFakePlugin(t)
	healthy.setManifest(v2TestManifest(), nil)
	healthy.setHandler(EventMatchSettled, func([]byte) (int, []byte) { return http.StatusOK, []byte(`{}`) })
	writePluginsJSON(t, configWith(entryFor("hosted", healthy, hex.EncodeToString(healthy.secret))))
	hub2, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub2.Close)
	waitFor(t, 5*time.Second, "replayed delivery acked", func() bool {
		return len(healthy.requestsOf("/v1/events/match.settled")) == 1
	})
	replayed := healthy.requestsOf("/v1/events/match.settled")[0]
	var envelope struct {
		EventID string `json:"eventId"`
		Event   string `json:"event"`
		Match   struct {
			MatchID        string `json:"matchId"`
			Outcome        string `json:"outcome"`
			TerminalReason string `json:"terminalReason"`
		} `json:"match"`
	}
	if err := json.Unmarshal(replayed.Body, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.EventID != queued[0].EventID || envelope.Event != EventMatchSettled {
		t.Fatalf("replay must reuse the eventId: %q vs %q", envelope.EventID, queued[0].EventID)
	}
	if envelope.Match.MatchID != "m_01TESTMATCH000000000000000" ||
		envelope.Match.Outcome != "unknown" || envelope.Match.TerminalReason != "engine_settlement_unavailable" {
		t.Fatalf("replayed payload = %+v", envelope.Match)
	}
	waitFor(t, 5*time.Second, "acked record removed from WAL", func() bool {
		left, err := os.ReadFile(wal.Path)
		return err == nil && strings.TrimSpace(string(left)) == ""
	})
}

// TestMatchSettledWALFailureBlocksAck 先持久化再 ack: WAL 写不进去时
// 结算口必须返回 false 并回滚 settled 占位 (不得把引擎交接当作完成),
// 同时把保证破坏计入 failed_handoff.
func TestMatchSettledWALFailureBlocksAck(t *testing.T) {
	isolateBase(t)
	outbox := t.TempDir()
	t.Cleanup(setOutboxOverride(t, outbox))
	blocked := filepath.Join(outbox, outboxFileName("hosted")+".jsonl")
	if err := os.MkdirAll(blocked, 0o700); err != nil { // 目标是目录 → 写必然失败
		t.Fatal(err)
	}

	failing := newFakePlugin(t)
	failing.setManifest(v2TestManifest(), nil)
	failing.setHandler(EventMatchSettled, func([]byte) (int, []byte) {
		return http.StatusInternalServerError, []byte(`{}`)
	})
	writePluginsJSON(t, configWith(entryFor("hosted", failing, hex.EncodeToString(failing.secret))))
	hub, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	waitFor(t, 5*time.Second, "plugin ready", func() bool { return hub.Status()[0].Ready })

	state := hostedState()
	hub.BindHostedMatch(state)
	if hub.SettleHostedMatchFromGameOver(nil) {
		t.Fatal("durable handoff failure must not be acked")
	}
	if state.Settled() {
		t.Fatal("settle placeholder must roll back when the WAL write failed")
	}
	if got := hub.Status()[0].FailedHandoff; got != 1 {
		t.Fatalf("failed_handoff = %d, want 1", got)
	}

	// 落盘恢复后同一比赛仍可结算 (回滚未污染状态), 且只发一次
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if !hub.SettleHostedMatchFromGameOver(nil) {
		t.Fatal("settle must succeed once the WAL dir is writable again")
	}
	if got := hub.Status()[0].FailedHandoff; got != 1 {
		t.Fatalf("failed_handoff changed on success: %d", got)
	}
	records := walRecords(t, blocked)
	if len(records) != 1 {
		t.Fatalf("WAL must hold exactly one settled record, got %d", len(records))
	}
	if !hub.SettleHostedMatchFromGameOver(nil) {
		t.Fatal("repeat settle must stay idempotent")
	}
	if again := walRecords(t, blocked); len(again) != 1 || again[0].EventID != records[0].EventID {
		t.Fatalf("repeat settle changed the WAL: %d record(s)", len(again))
	}
}

// walRecords 读回 deliver 档 WAL 里的记录 (每行一条)
func walRecords(t *testing.T, path string) []outboxRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []outboxRecord
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec outboxRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("corrupt WAL line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}
