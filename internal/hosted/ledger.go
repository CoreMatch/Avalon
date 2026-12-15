package hosted

// 回执账本: 竞赛操作的权威记录落盘.
//
// 流水线在引擎迁移前先写 pending 回执 (含 matchId), 之后每次状态迁移追加一条.
// 追加式 JSONL 让"引擎调用后崩溃"仍可回读同一个比赛身份, 也保证 ack 之前记录
// 已在盘上 (契约: records are persisted before the room path acknowledges).

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FileLedger 是按预留分文件的回执账本 (data/hosted-rooms/receipts/<id>.jsonl).
type FileLedger struct {
	mu  sync.Mutex
	dir string
}

// NewFileLedger 建账本目录; 目录不可用时返回错误, 由调用方决定是否降级.
func NewFileLedger(dir string) (*FileLedger, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("receipt ledger needs a directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &FileLedger{dir: dir}, nil
}

// Write 追加一条回执 (终态覆盖旧态: 读侧取最后一条).
func (l *FileLedger) Write(reservationID string, receipt *Receipt) error {
	if l == nil || receipt == nil {
		return nil
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	file, err := os.OpenFile(l.path(reservationID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(encoded, '\n')); err != nil {
		return err
	}
	return file.Sync()
}

// Read 返回某条操作最后落账的回执.
func (l *FileLedger) Read(reservationID, operationID string) (*Receipt, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	body, err := os.ReadFile(l.path(reservationID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found *Receipt
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		receipt := &Receipt{}
		if err := json.Unmarshal([]byte(line), receipt); err != nil {
			continue
		}
		if receipt.OperationID == operationID {
			found = receipt
		}
	}
	return found, nil
}

func (l *FileLedger) path(reservationID string) string {
	return filepath.Join(l.dir, safeFileName(reservationID)+".jsonl")
}

// safeFileName 预留 id 只含字母数字, 兜底剔除任何路径分隔符.
func safeFileName(value string) string {
	var builder strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			builder.WriteRune(r)
		}
	}
	if builder.Len() == 0 {
		return "reservation"
	}
	return builder.String()
}
