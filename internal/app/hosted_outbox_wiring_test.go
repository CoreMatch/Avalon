package app

// 托管房残留 deliver WAL 的父侧接管接线 (契约 avalon-plugin-v1 v1.4.0:
// 队列活在更长寿的 manager 侧, 房间目录回收后记录仍要送达).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CoreMatch/Avalon/internal/hosted"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/plugin/plugintest"
)

func TestWireHostedOutboxReclaimsOnStartAndOnRoomExit(t *testing.T) {
	base := setupBase(t)
	srv := plugintest.Start(t, false, "")
	plugintest.Install(t, srv.Entry("hosted"))
	root := filepath.Join(base, "data", "hosted-rooms", "plugin-outbox")

	// 上一轮运行残留的孤儿房间 (子进程没来得及交接) 必须在启动接线时被清扫
	leftover := filepath.Join(root, "room-previous")
	if err := writeHostedWAL(t, leftover); err != nil {
		t.Fatal(err)
	}

	rooms := hosted.NewManager(2, func(_ context.Context, spec hosted.LaunchSpec, _ func(hosted.ReadyRoom)) error {
		return writeHostedWAL(t, spec.OutboxDir) // 子进程退出前留下未送达的记录
	})
	t.Cleanup(rooms.Stop)
	rooms.SetOutboxRoot(root)
	wireHostedOutbox(rooms, root)

	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatal("a leftover hosted WAL must be reclaimed when the manager starts")
	}

	// 子进程退出即交接: 房间目录搬空后被删除, 记录改由父 hub 的 WAL 兜底
	view, err := rooms.Reserve(hosted.ReserveRequest{CreatorID: "p", RequestID: "req-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !waitHostedGone(filepath.Join(root, view.ID), 5*time.Second) {
		t.Fatal("the child outbox was never handed to the long-lived manager queue")
	}
}

// TestWireHostedOutboxWithoutRuntime 插件运行时未装配时不得崩, 也不得丢掉
// 记录 —— 交接缺席时 WAL 留在原地, 等父进程下次启动接管.
func TestWireHostedOutboxWithoutRuntime(t *testing.T) {
	base := setupBase(t)
	old := plugin.Default()
	plugin.SetDefault(nil)
	t.Cleanup(func() { plugin.SetDefault(old) })
	root := filepath.Join(base, "data", "hosted-rooms", "plugin-outbox")
	orphan := filepath.Join(root, "room-previous")
	if err := writeHostedWAL(t, orphan); err != nil {
		t.Fatal(err)
	}

	rooms := hosted.NewManager(1, func(_ context.Context, spec hosted.LaunchSpec, _ func(hosted.ReadyRoom)) error {
		return writeHostedWAL(t, spec.OutboxDir)
	})
	t.Cleanup(rooms.Stop)
	rooms.SetOutboxRoot(root)
	wireHostedOutbox(rooms, root)

	view, err := rooms.Reserve(hosted.ReserveRequest{CreatorID: "p", RequestID: "req-1"})
	if err != nil {
		t.Fatal(err)
	}
	if !waitHostedClosed(rooms, view.ID, 5*time.Second) {
		t.Fatal("room never closed")
	}
	for _, dir := range []string{orphan, filepath.Join(root, view.ID)} {
		if _, err := os.Stat(filepath.Join(dir, "hosted.jsonl")); err != nil {
			t.Fatalf("without a plugin runtime the WAL must stay put (%s): %v", dir, err)
		}
	}
}

// writeHostedWAL 在一个房间目录里落一条未送达的 match.settled WAL (模拟
// 托管子进程留下的文件: 文件名由插件名导出, 见 plugin.outboxFileName).
func writeHostedWAL(t *testing.T, dir string) error {
	t.Helper()
	if dir == "" {
		// 由 Manager 的启动协程调用, 这里只能把错误交回给它
		return errors.New("child outbox dir is empty")
	}
	record := map[string]any{
		"eventId":      "evt_reclaim",
		"event":        "match.settled",
		"enqueuedAtMs": time.Now().UnixMilli(),
		"body": `{"eventId":"evt_reclaim","event":"match.settled",` +
			`"match":{"matchId":"m_reclaim","outcome":"unknown"}}`,
	}
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "hosted.jsonl"), append(line, '\n'), 0o600)
}

func waitHostedGone(path string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func waitHostedClosed(rooms *hosted.Manager, id string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		reservation, err := rooms.Reservation(id)
		if err != nil {
			return false
		}
		if reservation.State == "closed" {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
