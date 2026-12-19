package hosted

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/file/plugindata"
)

func TestPrepareIsolatesHostedHelperData(t *testing.T) {
	lobby := t.TempDir()
	simulationData := filepath.Join(lobby, "gameData")
	if err := os.Mkdir(simulationData, 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"-Xmx512m", "-Davalonhelper.dataPath=" + lobby}
	cfg := LocalConfig{
		GameData:          simulationData,
		HelperPath:        filepath.Join(lobby, "avalon-helper.jar"),
		HelperArgs:        args,
		ServerConnectUUID: "lobby-connect-uuid",
	}

	for id, entryUUID := range map[string]string{"first": "", "second": "other-entry-uuid"} {
		dir := t.TempDir()
		if err := cfg.prepare(dir, LaunchSpec{ID: id, CreatorID: "creator", NativeServerUUID: entryUUID}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "data", "Config.json"))
		if err != nil {
			t.Fatal(err)
		}
		var core bean.CoreConfig
		if err := json.Unmarshal(raw, &core); err != nil {
			t.Fatal(err)
		}
		want := []string{args[0], args[1], "-Davalonhelper.dataPath=" + dir}
		if !slices.Equal(core.GameHelperArgs, want) {
			t.Fatalf("room %s Helper arguments = %v, want %v", id, core.GameHelperArgs, want)
		}
		settings, err := plugindata.Open(&file.FileUtils{Path: filepath.Join(dir, "data", "Settings.bin")})
		if err != nil {
			t.Fatal(err)
		}
		wantUUID := entryUUID
		if wantUUID == "" {
			wantUUID = cfg.ServerConnectUUID
		}
		if uuid := settings.GetString("serverConnectUuid", func() string { return "" }); uuid != wantUUID || settings.Size() != 1 {
			t.Fatalf("room %s UUID = %q, want only %q in settings", id, uuid, wantUUID)
		}
	}
}
