package plugin

// 托管房残留 deliver WAL 的父侧重放 (契约 v1.4.0 "队列活在更长寿的 manager
// 侧" + "房间关闭时收件人离线也要送达").
//
// 验收主场景: 插件离线 -> 已开赛托管房结算 (记录只能落 WAL) -> 子进程随房间
// 回收退出 -> 父 hub (新实例) 把该房间的 WAL 接过去投递成功, eventId 不变.

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/util/jsonutil"
)

// settledPath 投递端点路径
const settledPath = "/v1/events/match.settled"

// isReady 命名插件是否已完成协商可用
func isReady(h *Hub, name string) bool {
	for _, st := range h.Status() {
		if st.Name == name {
			return st.Ready
		}
	}
	return false
}

// offlineChildHub 模拟一个托管子进程: 插件全程离线, 已开赛房间结算后进程退出.
// 返回留在房间 WAL 里的那条 eventId (以及 WAL 文件本身, 供后续断言).
func offlineChildHub(t *testing.T, roomDir string) string {
	t.Helper()
	restore := setOutboxOverride(t, roomDir)
	t.Cleanup(restore)
	offline := newFakePlugin(t)
	offline.setManifest(v2TestManifest(), nil)
	offline.setHandler(EventMatchSettled, func([]byte) (int, []byte) {
		return http.StatusServiceUnavailable, []byte(`{}`)
	})
	writePluginsJSON(t, configWith(entryFor("hosted", offline, hex.EncodeToString(offline.secret))))
	hub, err := Load()
	if err != nil {
		t.Fatalf("child Load: %v", err)
	}
	waitFor(t, 5*time.Second, "child hub ready", func() bool { return isReady(hub, "hosted") })
	hub.BindHostedMatch(hostedState())
	if !hub.SettleHostedMatchFromGameOver(nil) {
		t.Fatal("settlement must be acked once it is written to the WAL")
	}
	source := resolveOutboxFile("", "hosted")
	waitFor(t, 5*time.Second, "offline plugin was tried and the record stayed in the WAL", func() bool {
		return len(offline.requestsOf(settledPath)) > 0 && len(walRecords(t, source.Path)) == 1
	})
	eventID := walRecords(t, source.Path)[0].EventID
	if eventID == "" {
		t.Fatal("reclaimed WAL record has no eventId")
	}
	hub.Close()      // 子进程退出: 这条记录此后再无人读
	restore()        // 房间目录不再是任何 hub 的 WAL 根, 父侧用的是自己的长寿目录
	return eventID
}

func TestReclaimHostedOutboxDeliversAfterRoomIsGone(t *testing.T) {
	base := isolateBase(t)
	roomDir := filepath.Join(base, "hosted-outbox", "room-old")
	if err := os.MkdirAll(roomDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantID := offlineChildHub(t, roomDir)

	// 长寿侧: 插件恢复可达, 父 hub 是新实例 (等价于父进程重启后接管).
	online := newFakePlugin(t)
	online.setManifest(v2TestManifest(), nil)
	online.setHandler(EventMatchSettled, func([]byte) (int, []byte) { return http.StatusOK, []byte(`{}`) })
	writePluginsJSON(t, configWith(entryFor("hosted", online, hex.EncodeToString(online.secret))))
	parent, err := Load()
	if err != nil {
		t.Fatalf("manager Load: %v", err)
	}
	t.Cleanup(parent.Close)
	waitFor(t, 5*time.Second, "manager hub ready", func() bool { return isReady(parent, "hosted") })

	if moved := parent.ReclaimHostedOutbox(roomDir); moved != 1 {
		t.Fatalf("reclaimed records = %d, want 1", moved)
	}
	if _, err := os.Stat(roomDir); !os.IsNotExist(err) {
		t.Fatal("reclaimed WAL and its empty room dir must be removed")
	}
	waitFor(t, 5*time.Second, "manager side delivered the reclaimed settlement", func() bool {
		return len(online.requestsOf(settledPath)) == 1
	})
	requests := online.requestsOf(settledPath)
	var envelope struct {
		EventID string `json:"eventId"`
		Event   string `json:"event"`
		Match   struct {
			MatchID        string `json:"matchId"`
			Outcome        string `json:"outcome"`
			TerminalReason string `json:"terminalReason"`
		} `json:"match"`
	}
	if err := json.Unmarshal(requests[0].Body, &envelope); err != nil {
		t.Fatalf("reclaimed body is not the original envelope: %v", err)
	}
	if envelope.EventID != wantID {
		t.Fatalf("reclaim changed eventId: got %q want %q", envelope.EventID, wantID)
	}
	if envelope.Event != EventMatchSettled || envelope.Match.MatchID != "m_01TESTMATCH000000000000000" ||
		envelope.Match.Outcome != "unknown" || envelope.Match.TerminalReason != "engine_settlement_unavailable" {
		t.Fatalf("reclaim changed payload: %s", requests[0].Body)
	}
	// ack 之后父侧 WAL 也清空; 再清扫不会重复投递.
	waitFor(t, 5*time.Second, "manager WAL drained after ack", func() bool {
		return len(walRecords(t, resolveOutboxFile("", "hosted").Path)) == 0
	})
	if moved := parent.ReclaimHostedOutboxes(filepath.Join(base, "hosted-outbox")); moved != 0 {
		t.Fatalf("second sweep re-imported %d records", moved)
	}
	if n := len(online.requestsOf(settledPath)); n != 1 {
		t.Fatalf("event delivered %d times, want exactly 1", n)
	}
}

func TestReclaimHostedOutboxKeepsSourceWhenParentWALUnwritable(t *testing.T) {
	base := isolateBase(t)
	roomDir := filepath.Join(base, "hosted-outbox", "room-old")
	if err := os.MkdirAll(roomDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantID := offlineChildHub(t, roomDir)

	// 父侧 WAL 路径被一个同名目录占住 -> 搬运的落盘前提不成立.
	blocked := filepath.Join(base, "data", "plugins", "outbox", outboxFileName("hosted")+".jsonl")
	if err := os.MkdirAll(filepath.Dir(blocked), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	online := newFakePlugin(t)
	online.setManifest(v2TestManifest(), nil)
	online.setHandler(EventMatchSettled, func([]byte) (int, []byte) { return http.StatusOK, []byte(`{}`) })
	writePluginsJSON(t, configWith(entryFor("hosted", online, hex.EncodeToString(online.secret))))
	parent, err := Load()
	if err != nil {
		t.Fatalf("manager Load: %v", err)
	}
	t.Cleanup(parent.Close)
	waitFor(t, 5*time.Second, "manager hub ready", func() bool { return isReady(parent, "hosted") })
	if moved := parent.ReclaimHostedOutbox(roomDir); moved != 0 {
		t.Fatalf("an unwritable manager WAL must not count as a handoff, got %d", moved)
	}
	source := filepath.Join(roomDir, outboxFileName("hosted")+".jsonl")
	if _, err := os.Stat(source); err != nil {
		t.Fatalf("source WAL must survive a failed handoff: %v", err)
	}
	if n := len(online.requestsOf(settledPath)); n != 0 {
		t.Fatalf("nothing may be delivered from an unbacked queue, got %d", n)
	}
	status := parent.Status()
	if len(status) != 1 || status[0].FailedHandoff != 1 {
		t.Fatalf("failed handoff not counted: %+v", status)
	}

	// 盘修好后重新清扫: 恰好一次投递, eventId 仍是子进程写下的那个.
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if moved := parent.ReclaimHostedOutbox(roomDir); moved != 1 {
		t.Fatalf("reclaimed records after the disk recovered = %d, want 1", moved)
	}
	waitFor(t, 5*time.Second, "delivery after the WAL became writable", func() bool {
		return len(online.requestsOf(settledPath)) == 1
	})
	if got := eventIDOf(t, online.requestsOf(settledPath)[0].Body); got != wantID {
		t.Fatalf("eventId after retry = %q, want %q", got, wantID)
	}
	if _, err := os.Stat(roomDir); !os.IsNotExist(err) {
		t.Fatal("room dir must be pruned once its WAL is handed over")
	}
}

func TestReclaimHostedOutboxesSkipsForeignAndPrunesEmptyDirs(t *testing.T) {
	base := isolateBase(t)
	root := filepath.Join(base, "hosted-outbox")
	foreign := filepath.Join(root, "room-ghost")
	empty := filepath.Join(root, "room-empty")
	live := filepath.Join(root, "room-live")
	for _, dir := range []string{foreign, empty, live} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// 已从配置里移除的插件留下的 WAL: 没有投递对象, 不许静默删掉.
	foreignFile := filepath.Join(foreign, outboxFileName("retired-plugin")+".jsonl")
	writeWALLine(t, foreignFile, outboxRecord{EventID: "evt_ghost", Event: EventMatchSettled,
		EnqueuedAtMs: time.Now().UnixMilli(), Body: `{"eventId":"evt_ghost"}`})
	liveFile := filepath.Join(live, outboxFileName("hosted")+".jsonl")
	writeWALLine(t, liveFile, outboxRecord{EventID: "evt_live", Event: EventMatchSettled,
		EnqueuedAtMs: time.Now().UnixMilli(),
		Body:         `{"eventId":"evt_live","event":"match.settled","match":{"matchId":"m_live"}}`})
	online := newFakePlugin(t)
	online.setManifest(v2TestManifest(), nil)
	online.setHandler(EventMatchSettled, func([]byte) (int, []byte) { return http.StatusOK, []byte(`{}`) })
	writePluginsJSON(t, configWith(entryFor("hosted", online, hex.EncodeToString(online.secret))))
	parent, err := Load()
	if err != nil {
		t.Fatalf("manager Load: %v", err)
	}
	t.Cleanup(parent.Close)
	waitFor(t, 5*time.Second, "manager hub ready", func() bool { return isReady(parent, "hosted") })
	if moved := parent.ReclaimHostedOutboxes(root); moved != 1 {
		t.Fatalf("reclaimed records = %d, want 1", moved)
	}
	waitFor(t, 5*time.Second, "the owned WAL was replayed", func() bool {
		return len(online.requestsOf(settledPath)) == 1
	})
	if got := eventIDOf(t, online.requestsOf(settledPath)[0].Body); got != "evt_live" {
		t.Fatalf("delivered eventId = %q, want evt_live", got)
	}
	if _, err := os.Stat(foreignFile); err != nil {
		t.Fatalf("foreign plugin WAL must be kept: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("non-empty room dir must be kept: %v", err)
	}
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatal("empty room dir must be pruned")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal("the outbox root itself must survive the sweep")
	}
}

// writeWALLine 按 Outbox.persist 的格式落一行 WAL (模拟子进程留下的文件).
func writeWALLine(t *testing.T, path string, rec outboxRecord) {
	t.Helper()
	if err := os.WriteFile(path, []byte(jsonutil.ToJSON(rec)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// eventIDOf 从事件信封里取 eventId (载荷权威字段, 与 WAL 记录同源).
func eventIDOf(t *testing.T, body []byte) string {
	t.Helper()
	var envelope struct {
		EventID string `json:"eventId"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	return envelope.EventID
}
