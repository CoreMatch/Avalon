package gateway

// 托管竞赛子进程侧的开赛交接 (父 Manager → 子 Avalon).
//
// 契约要求比赛身份在引擎迁移前就绑定并落盘: "records are persisted before
// the room path acknowledges the handoff". 子进程把 HostedMatchState 写进
// 自己的 /data (临时房间目录内也无妨 —— 权威副本是父侧回执账本里的 matchId),
// 写盘成功后才 ack, 再触发引擎开局。ack 之后父侧若崩, GET 回执仍可回读
// 同一个 matchId。

import (
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/data/global"
	"github.com/CoreMatch/Avalon/internal/game/room"
	"github.com/CoreMatch/Avalon/internal/hosted"
	"github.com/CoreMatch/Avalon/internal/plugin"
	"github.com/CoreMatch/Avalon/internal/util/file"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

// handleHostedMatchStart 仅存在于竞赛托管子进程 (配置带冻结快照).
func (g *Gateway) handleHostedMatchStart(w http.ResponseWriter, r *http.Request) {
	competition := global.Config.CascadeHostedCompetition
	if competition == nil {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "this backend does not host competition rooms")
		return
	}
	if r.PathValue("id") != g.cfg.BackendID {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "unknown hosted reservation")
		return
	}
	var spec hosted.StartSpec
	if err := decodeBody(w, r, &spec); err != nil {
		return
	}
	switch {
	case !validIdentifier(spec.MatchID):
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "matchId is required")
		return
	case spec.Generation == "" || spec.Generation != competition.Generation:
		writeErr(w, http.StatusConflict, CodeRoomConflict, "start handoff is bound to a stale room generation")
		return
	}
	hub := plugin.Default()
	if hub == nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "plugin runtime is not available")
		return
	}
	if hub.HostedMatch() != nil {
		writeErr(w, http.StatusConflict, CodeRoomConflict, "a match identity is already bound to this room")
		return
	}
	starters := make([]plugin.MatchSettledParticipant, 0, len(spec.Starters))
	for _, participant := range spec.Starters {
		starters = append(starters, plugin.MatchSettledParticipant{
			ParticipantRef: participant.ParticipantRef,
			Name:           participant.Name,
			Team:           participant.Team,
			Seat:           participant.Seat,
			Bot:            participant.Bot,
		})
	}
	state := &plugin.HostedMatchState{
		RoomCode:       g.cfg.RoomCode,
		Generation:     competition.Generation,
		FixtureID:      competition.FixtureID,
		RosterRevision: competition.RosterRevision,
		MatchID:        spec.MatchID,
		Revision:       spec.Revision,
		MapName:        spec.MapName,
		Starters:       starters,
		StartedAt:      spec.StartedAt,
	}
	if state.StartedAt.IsZero() {
		state.StartedAt = time.Now().UTC()
	}
	// 先持久化, 再 ack: 落盘失败即 500, 引擎绝不开局.
	if err := persistHostedMatch(state, competition); err != nil {
		log.Errorf("[Cascade]", "hosted match handoff persist failed: {0}", err)
		writeErr(w, http.StatusInternalServerError, CodeInternalError, "match identity could not be persisted")
		return
	}
	hub.BindHostedMatch(state)
	serverRoom := room.Default()
	if serverRoom == nil {
		g.rollbackHostedMatch(hub, state)
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "room is not available")
		return
	}
	if err := serverRoom.StartGame(); err != nil {
		// 比赛身份已分配且落盘, 绑定保留: 终局仍以 abandoned/unknown 结算,
		// 父侧回执停在可裁决状态.
		log.Warnf("[Cascade]", "hosted match start failed for {0}: {1}", spec.MatchID, err)
		writeErr(w, http.StatusInternalServerError, CodeInternalError, "engine could not start the match")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"matchId": spec.MatchID, "revision": spec.Revision})
}

// rollbackHostedMatch 交接未成时撤销绑定 (仅未被引擎采用的时刻).
func (g *Gateway) rollbackHostedMatch(hub *plugin.Hub, state *plugin.HostedMatchState) {
	if hub == nil || state == nil {
		return
	}
	hub.BindHostedMatch(nil)
}

// persistHostedMatch 把绑定快照写进子进程 /data/HostedMatch.json.
func persistHostedMatch(state *plugin.HostedMatchState, competition *bean.HostedCompetition) error {
	record := struct {
		MatchID        string                           `json:"matchId"`
		Generation     string                           `json:"generation"`
		RoomCode       string                           `json:"roomCode"`
		Revision       int                              `json:"revision"`
		FixtureID      string                           `json:"fixtureId"`
		RosterRevision int                              `json:"rosterRevision"`
		MapName        string                           `json:"mapName,omitempty"`
		StartedAt      time.Time                        `json:"startedAt"`
		Competition    *bean.HostedCompetition          `json:"competition,omitempty"`
		Starters       []plugin.MatchSettledParticipant `json:"starters"`
	}{
		MatchID: state.MatchID, Generation: state.Generation, RoomCode: state.RoomCode,
		Revision: state.Revision, FixtureID: state.FixtureID, RosterRevision: state.RosterRevision,
		MapName: state.MapName, StartedAt: state.StartedAt, Competition: competition, Starters: state.Starters,
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := file.GetFolder("/data").ToFile("HostedMatch.json").Path
	return os.WriteFile(path, payload, 0o600)
}

func validIdentifier(value string) bool {
	return value != "" && len(value) <= 128
}
