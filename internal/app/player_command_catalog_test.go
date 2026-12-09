package app

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/CoreMatch/Avalon/internal/command/relay"
	cmd "github.com/CoreMatch/Avalon/internal/util/game/command"
)

// TestPlayerCommandCatalog compares the Headless and Relay registrations to the shared catalog.
func TestPlayerCommandCatalog(t *testing.T) {
	path := os.Getenv("PLAYER_COMMAND_CATALOG")
	if path == "" {
		t.Skip("shared catalog checkout not configured")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Avalon []string
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}

	headlessHandler := cmd.NewHandler("/")
	registerHeadlessPlayerCommands(headlessHandler, nil)
	relayHandler := cmd.NewHandler("/")
	relay.RegisterRelayClientCommands(relayHandler)

	names := make(map[string]struct{})
	for _, handler := range []*cmd.Handler{headlessHandler, relayHandler} {
		for _, command := range handler.CommandList() {
			names[command.Text] = struct{}{}
		}
	}
	if got := slices.Sorted(maps.Keys(names)); !slices.Equal(got, catalog.Avalon) {
		t.Fatalf("registered Avalon commands = %v, catalog = %v", got, catalog.Avalon)
	}
}
