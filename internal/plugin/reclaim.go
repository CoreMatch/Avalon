// 托管房残留 deliver WAL 的父侧重放 (契约 avalon-plugin-v1 v1.4.0).
//
// 竞赛托管子进程把 deliver 档 WAL 写在持久目录 (internal/hosted 注入的
// -Davalonhelper.pluginOutbox), 那里比临时房间目录长寿; 但"长寿"只解决
// 存活, 不解决投递: 插件在子进程存活期间一直不可达, 子进程随房间回收而死,
// 记录就永远躺在无人读取的文件里. 契约要求队列活在更长寿的 manager 侧, 且
// 房间关闭时收件人离线也要最终送达 —— 承担方就是本文件的父 hub 清扫.
//
// 搬运方向: 子进程 WAL -> 父 hub 自己的队列 (Outbox, Persist=true). 搬运
// 成功的判据是"已写进父侧 WAL", 之后才删源文件; 父侧写盘失败则源文件保留,
// 下一轮清扫重试. eventId 与 EnqueuedAtMs 原样携带, 因此插件去重、退避重试、
// 过期丢弃 (maxEventAgeHours) 与容量逐出语义全部沿用既有投递路径, 这里不
// 另建一套投递循环.
package plugin

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

// ReclaimHostedOutbox 重放一个托管房子进程的 outbox 目录: 把其中每个可归属
// 插件的 deliver WAL 记录搬进父 hub 队列, 落盘后删除源文件, 目录空了删目录.
// 返回搬进的记录数. dir 是单个房间目录 (托管 Manager 交接钩子的入参).
func (h *Hub) ReclaimHostedOutbox(dir string) int {
	if dir == "" || h == nil {
		return 0
	}
	return h.reclaimOutbox(dir, true)
}

// ReclaimHostedOutboxes 清扫 outbox 根目录下所有房间子目录 (父进程重启后
// 残留的孤儿房间: 上一轮运行没来得及交接, 或交接钩子中途失败). 根目录本身
// 不删除.
func (h *Hub) ReclaimHostedOutboxes(root string) int {
	if root == "" || h == nil {
		return 0
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	moved := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		moved += h.reclaimOutbox(filepath.Join(root, e.Name()), true)
	}
	return moved
}

// reclaimOutbox 清扫一个目录 (含其子目录) 下所有 jsonl WAL. removeDir 为真
// 时, 目录清空后连目录一起删.
func (h *Hub) reclaimOutbox(dir string, removeDir bool) int {
	files := listWALFiles(dir)
	moved := 0
	for _, f := range files {
		owner := h.pluginForOutboxFile(f.Name())
		if owner == nil {
			// 插件已从配置里移除 / 被禁用: 没有投递对象, 保留文件并告警,
			// 不静默丢弃 (配置漂移是运维问题, 不是数据问题).
			log.Warnf("[Plugin]", "no enabled plugin owns hosted WAL {0}, leaving it", f.PathString())
			continue
		}
		moved += owner.reclaimWAL(f)
	}
	if removeDir && dirEmpty(dir) {
		_ = os.Remove(dir)
	}
	return moved
}

// pluginForOutboxFile 按 WAL 文件名反查归属插件 (文件名由 outboxFileName
// 从插件名导出, 因此映射唯一).
func (h *Hub) pluginForOutboxFile(base string) *Plugin {
	for _, p := range h.plugins {
		if p.disabled {
			continue
		}
		if outboxFileName(p.entry.Name)+".jsonl" == base {
			return p
		}
	}
	return nil
}

// reclaimWAL 把一个源 WAL 的可解析记录搬进本插件队列, 整体原子: 只有父侧
// WAL 落盘成功才算搬成 (删源文件), 否则撤回内存副本并保留源文件.
//
// 全或无而非"先投起来": 源文件此时仍是唯一的持久副本, 若把记录留在内存里
// 投递, 一次 ack 成功 + 源文件残留的组合会在下一轮清扫里重新投递同一个
// eventId —— 契约允许 at-least-once, 但既然搬运能做成原子的, 就没必要制造
// 重复. 唯一无法消除的重复窗口是"父侧已投递成功但进程在删源文件前崩溃",
// 由插件按 eventId 去重兜底.
func (p *Plugin) reclaimWAL(source *file.FileUtils) int {
	data, err := source.ReadFileBytes()
	if err != nil {
		// 读不动 (权限/竞态删除): 本轮放弃, 留给下一次清扫.
		return 0
	}
	queued := p.outbox.queuedIDs()
	imported := make(map[string]bool)
	moved := 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec outboxRecord
		if err := jsonUnmarshal([]byte(line), &rec); err != nil || rec.EventID == "" || rec.Body == "" {
			p.dropped.Add(1)
			log.Warnf("[Plugin]", "{0}: discarding unreadable hosted WAL line in {1}", p.entry.Name, source.PathString())
			continue
		}
		if queued[rec.EventID] || imported[rec.EventID] {
			// 上一轮已搬过 (源文件删除失败) 或同文件内重复: eventId 相同, 不搬.
			continue
		}
		imported[rec.EventID] = true
		rec.Persist = true
		dropped, _ := p.outbox.append(rec)
		if dropped > 0 {
			p.evicted.Add(int64(dropped))
			p.dropped.Add(int64(dropped))
			log.Warnf("[Plugin]", "{0}: hosted reclaim hit capacity, dropped {1} oldest event(s)", p.entry.Name, dropped)
		}
		moved++
	}
	if err := p.outbox.flush(); err != nil {
		// 父侧写盘失败 ⇒ 撤回这批副本 (不许留在队列里"复活"), 源文件留着,
		// 下一轮清扫重来; 计入 failed_handoff (先持久化再 ack 的前提被打破).
		if len(imported) > 0 {
			p.outbox.filterDrop(func(rec outboxRecord) bool { return imported[rec.EventID] })
			p.failedHandoff.Add(1)
		}
		log.Warnf("[Plugin]", "{0}: hosted reclaim persist failed, keeping {1}: {2}", p.entry.Name, source.PathString(), err)
		return 0
	}
	// 落盘成功才算交接完成, 此后记录由父侧 WAL 兜底, 删源文件.
	// 不 wake 的话记录要等投递退避睡醒才动 —— 房间已回收, 没人该再等.
	p.wake()
	source.Delete()
	return moved
}

func dirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return len(entries) == 0
}

// listWALFiles 列出目录下全部 deliver WAL. 房间目录由托管 Manager 以绝对路径
// 给出, 不能走 file.GetFolder —— 它会把入参当相对路径拼到 basePath 之后.
func listWALFiles(dir string) []*file.FileUtils {
	var out []*file.FileUtils
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(path), ".jsonl") {
			out = append(out, &file.FileUtils{Path: path})
		}
		return nil
	})
	return out
}
