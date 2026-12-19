package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/CoreMatch/Avalon/internal/data/global"
)

const lobbyPageSize = 4

type lobbyRoom struct {
	Code       string `json:"code"`
	Title      string `json:"title"`
	Players    int    `json:"players"`
	MaxPlayers int    `json:"maxPlayers"`
}

type lobbyRequest struct {
	Event    string      `json:"event"`
	Prompt   int32       `json:"prompt,omitempty"`
	Input    string      `json:"input,omitempty"`
	Capacity string      `json:"capacity"`
	Rooms    []lobbyRoom `json:"rooms"`
}

type lobbyResponse struct {
	Action string `json:"action"`
	Prompt int32  `json:"prompt,omitempty"`
	Text   string `json:"text,omitempty"`
	Code   string `json:"code,omitempty"`
}

type lobbyWorkflow struct {
	page     int
	sequence int32
	active   int32
}

func navigationEvent(event string) bool {
	switch event {
	case "open", "input", "unavailable", "goto":
		return true
	default:
		return false
	}
}

func (g *Gateway) handleLobbyStep(w http.ResponseWriter, r *http.Request) {
	peer := g.forwardingPeer(r.RemoteAddr, r.TLS)
	if peer == "" {
		writeErr(w, http.StatusForbidden, CodeForbidden, "trusted lobby peer required")
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	d.DisallowUnknownFields()
	var req lobbyRequest
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || !req.valid() {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid lobby input")
		return
	}
	if !global.Config.CascadeLobby && !navigationEvent(req.Event) {
		writeErr(w, http.StatusForbidden, CodeForbidden, "navigation workflow unavailable in this room")
		return
	}
	creator := global.Config.CascadeHostedCreatorID
	restrictedHostedWorkflow := global.Config.CascadeLobby &&
		(global.Config.CascadeHostedCompetition != nil || (req.Event == "publish") != (creator != ""))
	if restrictedHostedWorkflow && !navigationEvent(req.Event) {
		writeErr(w, http.StatusForbidden, CodeForbidden, "workflow unavailable in this room")
		return
	}
	s := g.registry.Get(r.PathValue("sessionID"))
	if s == nil {
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "lobby session is absent")
		return
	}
	s.mu.Lock()
	if peer != s.forwardingPeer || s.state != StateBound || !time.Now().Before(s.forwarded.ExpiresAt) ||
		(s.forwarded.Method != "local" && s.forwarded.Method != "enhanced") ||
		((!global.Config.CascadeLobby || restrictedHostedWorkflow) && navigationEvent(req.Event) && s.admittedAtGeneration.IsZero()) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, CodeForbidden, "signed-in lobby session required")
		return
	}
	zh := strings.HasPrefix(s.forwarded.Locale, "zh")
	if req.Event == "publish" {
		allowed := s.playerID == creator && !s.admittedAtGeneration.IsZero() && strings.TrimSpace(req.Input) == ""
		s.mu.Unlock()
		result := lobbyResponse{Action: "publish"}
		if !allowed {
			result = lobbyResponse{Action: "stay", Text: "Only the host of an active room can use /publish."}
			if zh {
				result.Text = "只有已进入房间的房主可以使用 /publish。"
			}
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	result, accepted := s.lobby.step(req, zh)
	s.mu.Unlock()
	if !accepted {
		writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, "lobby prompt is stale")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (r lobbyRequest) valid() bool {
	switch r.Event {
	case "open", "input", "unavailable", "creation_failed", "goto", "publish":
	default:
		return false
	}
	switch r.Capacity {
	case "available", "full", "unsupported":
	default:
		return false
	}
	if len(r.Rooms) > 256 || utf8.RuneCountInString(r.Input) > 256 || (r.Event == "input") != (r.Prompt > 0) {
		return false
	}
	for _, room := range r.Rooms {
		if !validLobbyCode(room.Code) || utf8.RuneCountInString(room.Title) > 128 || room.Players < 0 || room.MaxPlayers < 0 {
			return false
		}
	}
	return true
}

func validLobbyCode(code string) bool {
	return code != "" && len(code) <= 128 && strings.IndexFunc(code, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) < 0
}

func (s *lobbyWorkflow) step(req lobbyRequest, zh bool) (lobbyResponse, bool) {
	local := func(en, cn string) string {
		if zh {
			return cn
		}
		return en
	}
	var lines []string
	switch req.Event {
	case "open":
		if strings.TrimSpace(req.Input) != "" {
			return lobbyResponse{Action: "stay", Text: local("Usage: /rooms", "用法: /rooms")}, true
		}
		s.page = 0
	case "unavailable":
		lines = append(lines, local("That room is unavailable.", "该房间已不可用。"))
	case "creation_failed":
		lines = append(lines, local("Could not start a room. Please try again.", "暂时无法创建房间，请重试。"))
	case "goto", "input":
		if req.Event == "input" && req.Prompt != s.active {
			return lobbyResponse{}, false
		}
		s.active = 0
		value := strings.TrimSpace(req.Input)
		if req.Event == "input" {
			switch strings.ToLower(value) {
			case "0":
				return lobbyResponse{Action: "stay"}, true
			case "list":
				s.page++
				value = ""
			case "new":
				if req.Capacity == "available" {
					return lobbyResponse{Action: "create", Text: local("Starting your room…", "正在创建房间…")}, true
				}
				value = ""
			}
		}
		if validLobbyCode(value) {
			return lobbyResponse{Action: "join", Code: value}, true
		}
		if req.Event == "goto" {
			return lobbyResponse{Action: "stay", Text: local("Usage: /goto <room code>", "用法 /goto <房间码>")}, true
		}
	}
	switch req.Capacity {
	case "available":
		lines = append(lines, local("new  Create a room by invitation code", "new  创建仅凭邀请码进入的房间"))
	case "full":
		lines = append(lines, local("All room slots are in use. You can still join a room.", "建房名额暂满，你仍可加入现有房间。"))
	}
	start := s.page * lobbyPageSize
	if start >= len(req.Rooms) {
		s.page, start = 0, 0
	}
	if len(req.Rooms) == 0 {
		lines = append(lines, local("No rooms available.", "当前没有可用房间。"))
	} else {
		lines = append(lines, local("Enter a room code to join.", "输入房间码加入。"))
		for _, item := range req.Rooms[start:min(start+lobbyPageSize, len(req.Rooms))] {
			title := []rune(strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, item.Title))
			if len(title) > 32 {
				title = append(title[:32], '…')
			}
			lines = append(lines, fmt.Sprintf("%s  %s  %d/%d", item.Code, string(title), item.Players, item.MaxPlayers))
		}
	}
	if len(req.Rooms) > lobbyPageSize {
		lines = append(lines, local("list  More rooms", "list  更多房间"))
	}
	lines = append(lines, local("0  Stay in lobby", "0  留在大厅"))
	if s.sequence == 2147483647 {
		return lobbyResponse{}, false
	}
	s.sequence++
	s.active = s.sequence
	return lobbyResponse{Action: "prompt", Prompt: s.active, Text: strings.Join(lines, "\n")}, true
}
