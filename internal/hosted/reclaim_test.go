package hosted

// 托管子进程退出后的 outbox 交接钩子 (契约: deliver 队列活在更长寿的
// manager 侧, 房间关闭时收件人离线也要最终送达).

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOutboxReclaimHandsOffAfterChildExit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "hosted-rooms", "plugin-outbox")
	handoffs := make(chan string, 4)

	var manager *Manager
	launch := func(_ context.Context, spec LaunchSpec, _ func(ReadyRoom)) error {
		if spec.OutboxDir == "" {
			t.Errorf("room %s has no persistent outbox dir", spec.ID)
			return nil
		}
		// 子进程退出前留下没能送达的一条 deliver WAL
		if err := os.MkdirAll(spec.OutboxDir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(spec.OutboxDir, "hosted.jsonl"), []byte("{}\n"), 0o600)
	}
	manager = NewManager(2, launch)
	t.Cleanup(manager.Stop)
	manager.SetOutboxRoot(root)
	manager.SetOutboxReclaim(func(dir string) int {
		if _, err := os.Stat(filepath.Join(dir, "hosted.jsonl")); err != nil {
			// 交接必须发生在子进程退出之后: 它写下的 WAL 此刻已经在了
			t.Errorf("child WAL is not durable before the handoff: %v", err)
		}
		// 重放是文件 IO, 不得抱着 m.mu 做 (否则死锁在这里)
		free := make(chan struct{})
		go func() {
			defer close(free)
			_, _ = manager.Reservation(filepath.Base(dir))
		}()
		select {
		case <-free:
		case <-time.After(2 * time.Second):
			t.Error("reclaim hook runs while holding the manager lock")
		}
		handoffs <- dir
		return 1
	})

	ids := make(map[string]bool)
	for _, req := range []ReserveRequest{
		{CreatorID: "svc", RequestID: "req-a", HostKind: HostKindService, Competition: validCompetition()},
		{CreatorID: "p", RequestID: "req-b"},
	} {
		view, err := manager.Reserve(req)
		if err != nil {
			t.Fatalf("reserve %s: %v", req.RequestID, err)
		}
		ids[view.ID] = true
	}

	seen := make(map[string]bool)
	for i := 0; i < 2; i++ {
		select {
		case dir := <-handoffs:
			id := filepath.Base(dir)
			if !ids[id] {
				t.Fatalf("handoff for an unknown room: %q", dir)
			}
			if seen[id] {
				t.Fatalf("room %s handed off twice", id)
			}
			seen[id] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d room(s) handed off their outbox", len(seen))
		}
	}
	select {
	case dir := <-handoffs:
		t.Fatalf("extra handoff: %q", dir)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestOutboxReclaimIsOptional 钩子没接 / 房间没有持久目录时不得出错也不得
// 乱调: 没目录时无从交接, 有目录时 WAL 原样留在原地等父进程下次清扫.
func TestOutboxReclaimIsOptional(t *testing.T) {
	calls := make(chan string, 4)
	launch := func(_ context.Context, spec LaunchSpec, _ func(ReadyRoom)) error {
		if spec.OutboxDir != "" {
			t.Errorf("no outbox root configured, but got dir %q", spec.OutboxDir)
		}
		return nil
	}
	manager := NewManager(1, launch)
	t.Cleanup(manager.Stop)
	manager.SetOutboxReclaim(func(dir string) int { calls <- dir; return 0 })
	if _, err := manager.Reserve(ReserveRequest{CreatorID: "p", RequestID: "req-1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case dir := <-calls:
		t.Fatalf("reclaim ran for a room with no persistent dir: %q", dir)
	case <-time.After(500 * time.Millisecond):
	}

	// 无钩子: 回收后的 WAL 必须还在持久目录里 (交接缺席不等于丢弃)
	root := filepath.Join(t.TempDir(), "plugin-outbox")
	second := NewManager(1, func(_ context.Context, spec LaunchSpec, _ func(ReadyRoom)) error {
		if err := os.MkdirAll(spec.OutboxDir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(spec.OutboxDir, "hosted.jsonl"), []byte("{}\n"), 0o600)
	})
	t.Cleanup(second.Stop)
	second.SetOutboxRoot(root)
	view, err := second.Reserve(ReserveRequest{CreatorID: "p", RequestID: "req-2"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		reservation, err := second.Reservation(view.ID)
		if err != nil {
			t.Fatal(err)
		}
		if reservation.State == "closed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("room never closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(root, view.ID, "hosted.jsonl")); err != nil {
		t.Fatalf("an unreclaimed WAL must survive the room: %v", err)
	}
}
