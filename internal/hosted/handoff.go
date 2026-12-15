package hosted

// 引擎交接的默认传输: 父 Manager → 托管子进程控制面.
//
// 一次开赛 = 一次 POST, 子进程在 ack 前绑定并落盘比赛身份; 失败/超时必须
// 如实回报, 由流水线把回执停在可裁决状态 (绝不静默重试第二次开局).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// HandoffTimeout 开赛交接的上限 (引擎开局含读图, 给足但必须有界).
const HandoffTimeout = 60 * time.Second

// HTTPHandoff 把 StartSpec 交给子进程的 match/start 端点.
func HTTPHandoff(ctx context.Context, spec StartSpec) error {
	if strings.TrimSpace(spec.ControlURL) == "" {
		return fmt.Errorf("hosted room has no control URL")
	}
	body, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, HandoffTimeout)
	defer cancel()
	url := strings.TrimRight(spec.ControlURL, "/") + "/v1/hosted-rooms/" + spec.ReservationID + "/match/start"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("room returned %s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	return nil
}
