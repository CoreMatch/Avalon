package gateway

import (
	"strings"
	"testing"
)

func TestLobbyWorkflowConsumesPromptsAndOwnsActions(t *testing.T) {
	var workflow lobbyWorkflow
	request := lobbyRequest{Event: "open", Capacity: "available"}
	for _, code := range []string{"R1", "R2", "R3", "R4", "R5"} {
		request.Rooms = append(request.Rooms, lobbyRoom{Code: code, Title: "Room", Players: 1, MaxPlayers: 10})
	}
	first, ok := workflow.step(request, true)
	if !ok || first.Action != "prompt" || !strings.Contains(first.Text, "创建") || strings.Contains(first.Text, "R5") {
		t.Fatalf("unexpected first page %+v", first)
	}
	request.Event, request.Prompt, request.Input = "input", first.Prompt, "list"
	second, ok := workflow.step(request, true)
	if !ok || second.Prompt == first.Prompt || !strings.Contains(second.Text, "R5") {
		t.Fatalf("unexpected second page %+v", second)
	}
	request.Input = "new"
	if _, ok := workflow.step(request, true); ok {
		t.Fatal("accepted a reply to an obsolete prompt")
	}
	request.Prompt = second.Prompt
	creation, ok := workflow.step(request, true)
	if !ok || creation.Action != "create" || creation.Text == "" {
		t.Fatalf("unexpected creation action %+v", creation)
	}
	if _, ok := workflow.step(request, true); ok {
		t.Fatal("accepted a duplicate creation")
	}
	request.Event, request.Prompt, request.Input = "goto", 0, " A0412 "
	join, ok := workflow.step(request, false)
	if !ok || join.Action != "join" || join.Code != "A0412" {
		t.Fatalf("unexpected private code action %+v", join)
	}
}
