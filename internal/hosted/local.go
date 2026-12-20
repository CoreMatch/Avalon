package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/file/plugindata"
)

type LocalConfig struct {
	Executable        string
	Root              string
	GameData          string
	HelperPath        string
	JavaPath          string
	HelperArgs        []string
	ServerConnectUUID string
	CommandCutover    bool
	SignInURL         string
}

func LocalLauncher(cfg LocalConfig) (Launch, error) {
	for _, path := range []string{cfg.Executable, cfg.Root, cfg.GameData, cfg.HelperPath} {
		if !filepath.IsAbs(path) {
			return nil, errors.New("hosted runtime paths must be absolute")
		}
	}
	for _, path := range []string{cfg.Executable, cfg.HelperPath, cfg.GameData} {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(cfg.Root, 0o700); err != nil {
		return nil, err
	}
	return cfg.launch, nil
}

func (cfg LocalConfig) launch(ctx context.Context, spec LaunchSpec, ready func(ReadyRoom)) error {
	id := spec.ID
	dir, err := os.MkdirTemp(cfg.Root, "room-"+id+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// deliver 档 WAL (game.over / match.settled) 必须活过临时房间目录的回收,
	// 因此落在 Root 之下、临时目录之外的持久子目录 (契约: queue lives in the
	// longer-lived Avalon side outside the temporary per-room data directory).
	outbox := spec.OutboxDir
	if outbox == "" {
		outbox = filepath.Join(cfg.Root, "plugin-outbox", id)
	}
	if err := os.MkdirAll(outbox, 0o700); err != nil {
		return err
	}
	if err := cfg.prepare(dir, spec); err != nil {
		return err
	}
	args := []string{"-noPrint", "-Davalonhelper.basePath=" + dir, "-Davalonhelper.pluginOutbox=" + outbox}
	cmd := exec.CommandContext(ctx, cfg.Executable, args...)
	cmd.Dir = dir
	configureParentExit(cmd)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 8 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	var exitError error
	go func() {
		exitError = cmd.Wait()
		close(done)
	}()
	startupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	room, err := waitReady(startupCtx, done, dir, id)
	cancel()
	if err != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		return err
	}
	ready(room)
	<-done
	return exitError
}

func (cfg LocalConfig) prepare(dir string, spec LaunchSpec) error {
	id, creatorID, competition := spec.ID, spec.CreatorID, spec.Competition
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		return err
	}
	if err := os.CopyFS(filepath.Join(data, "gameData"), os.DirFS(cfg.GameData)); err != nil {
		return err
	}
	// Preserve the entry's native identity namespace across the hosted handoff.
	settings, err := plugindata.Open(&file.FileUtils{Path: filepath.Join(data, "Settings.bin")})
	if err != nil {
		return err
	}
	entryUUID := spec.NativeServerUUID
	if entryUUID == "" {
		entryUUID = cfg.ServerConnectUUID
	}
	settings.SetString("serverConnectUuid", entryUUID)
	if err := settings.Save(); err != nil {
		return err
	}
	core := bean.NewCoreConfig()
	core.Port, core.UplistEnable = 0, false
	core.CascadeEnable, core.CascadeLobby, core.CascadeHideRoom = true, true, true
	core.RoomRole = "ordinary"
	core.CascadeBackendID, core.CascadeRoomCode, core.CascadeHostedCreatorID = id, id, creatorID
	core.CascadeGameBindIP, core.CascadeControlAddr = "127.0.0.1", "127.0.0.1:0"
	core.CascadeReportEndpoints, core.CascadeTrustMode = true, "ip"
	core.TrustedCascadeIPs, core.ClientStart = []string{"127.0.0.1"}, "deny"
	core.CommandCutover, core.DirectChatSignInURL = cfg.CommandCutover, cfg.SignInURL
	// 竞赛托管子进程: 预留时冻结的快照 (含 generation) 随配置下发, 子进程据此
	// 呈现 competition 房语义; 玩家托管房恒为 nil, 配置字节不变.
	core.CascadeHostedCompetition = competition
	core.JavaPath, core.GameHelperPath = cfg.JavaPath, cfg.HelperPath
	// The Helper otherwise stores data beside the shared JAR, in the lobby's directory.
	core.GameHelperArgs = append(append([]string(nil), cfg.HelperArgs...), "-Davalonhelper.dataPath="+dir)
	server := bean.NewServerConfig()
	server.ServerID, server.OneAdmin, server.EnableAI = id, false, true
	server.AutoStartMinPlayerSize, server.SaveRePlayFile = -1, false
	for name, value := range map[string]any{"Config.json": core, "ConfigServer.json": server} {
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(data, name), payload, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func waitReady(ctx context.Context, done <-chan struct{}, dir, id string) (ReadyRoom, error) {
	probe := http.Client{Timeout: time.Second}
	defer probe.CloseIdleConnections()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ReadyRoom{}, ctx.Err()
		case <-done:
			return ReadyRoom{}, errors.New("hosted Avalon exited before its room became ready")
		case <-ticker.C:
			if room, err := probeRoom(ctx, &probe, dir, id); err == nil {
				return room, nil
			}
		}
	}
}

func probeRoom(ctx context.Context, client *http.Client, dir, id string) (ReadyRoom, error) {
	var addresses struct {
		BackendID      string
		GameAddress    string
		ControlAddress string
	}
	file, err := os.Open(filepath.Join(dir, "data", "CascadeEndpoints.json"))
	if err != nil {
		return ReadyRoom{}, err
	}
	err = json.NewDecoder(file).Decode(&addresses)
	_ = file.Close()
	if err != nil || addresses.BackendID != id || !validLoopback(addresses.GameAddress) || !validLoopback(addresses.ControlAddress) {
		return ReadyRoom{}, errors.New("invalid hosted room endpoint report")
	}
	base := "http://" + addresses.ControlAddress
	var health struct{ BackendID, Status string }
	if err := readControl(ctx, client, base+"/v1/health", &health); err != nil || health.BackendID != id || health.Status != "ready" {
		return ReadyRoom{}, errors.New("hosted Avalon is not ready")
	}
	var snapshot struct {
		BackendID                string
		ExactRoomInstanceBinding bool
		Rooms                    []struct {
			Code      string
			CreatedAt time.Time
		}
	}
	if err := readControl(ctx, client, base+"/v1/rooms", &snapshot); err != nil || snapshot.BackendID != id || !snapshot.ExactRoomInstanceBinding || len(snapshot.Rooms) != 1 {
		return ReadyRoom{}, errors.New("hosted room snapshot is unavailable")
	}
	room := snapshot.Rooms[0]
	if room.Code != id || room.CreatedAt.IsZero() {
		return ReadyRoom{}, errors.New("hosted room snapshot has the wrong generation")
	}
	return ReadyRoom{BackendID: id, RoomCode: id, CreatedAt: room.CreatedAt, GameAddress: addresses.GameAddress, ControlURL: base}, nil
}

func validLoopback(address string) bool {
	host, portText, err := net.SplitHostPort(address)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	return err == nil && portErr == nil && host == "127.0.0.1" && port > 0
}

func readControl(ctx context.Context, client *http.Client, url string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("hosted control HTTP status %d", response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(out)
}
