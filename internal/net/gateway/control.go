package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/global"
	cmd "github.com/CoreMatch/Avalon/internal/util/game/command"
	"github.com/CoreMatch/Avalon/internal/util/log"
)

// 契约 "Errors and retries" (Cascade-Backend-v1.md :137-164) 的稳定错误码.
// 应答形状固定为 {"code","message"} (openapi BackendError).
const (
	CodeInvalidRequest          = "INVALID_REQUEST"
	CodeSessionNotFound         = "SESSION_NOT_FOUND"
	CodeSessionExpired          = "SESSION_EXPIRED"
	CodeSessionIdentityInvalid  = "SESSION_IDENTITY_INVALID"
	CodeSessionIdentityReplayed = "SESSION_IDENTITY_REPLAYED"
	CodeSessionIdentityConflict = "SESSION_IDENTITY_CONFLICT"
	CodeRoomNotFound            = "ROOM_NOT_FOUND"
	CodeRoomConflict            = "ROOM_CONFLICT"
	CodeBackendNotReady         = "BACKEND_NOT_READY"
	CodeInternalError           = "INTERNAL_ERROR"
	// CodeForbidden 信任档位拒绝 (来源 IP / 客户端证书指纹不匹配).
	// 有意修正 (作者已批准, 2026-11-04; DECISIONS D-24): 契约错误码表
	// 未含信任拒绝, 新增此码, 待契约升版收录.
	CodeForbidden = "FORBIDDEN"
)

// ServeControl 启动 /v1 控制面. 传输随信任档位: 配置了服务端证书走 TLS,
// 否则明文 (DECISIONS D-24). 阻塞直到 Stop/出错.
func (g *Gateway) ServeControl() error {
	ln, err := net.Listen("tcp", g.cfg.ControlAddr)
	if err != nil {
		return err
	}
	if g.tlsCfg != nil {
		log.Clog("[Cascade] control API listening on {0} (TLS)", g.cfg.ControlAddr)
	} else {
		log.Clog("[Cascade] control API listening on {0} (明文)", g.cfg.ControlAddr)
	}
	return g.ServeControlOn(ln)
}

// ServeControlOn 在既有监听器上服务控制面 (测试注入 :0 监听器用).
// 阻塞直到监听器关闭/出错.
func (g *Gateway) ServeControlOn(ln net.Listener) error {
	g.controlMu.Lock()
	if g.stopped {
		g.controlMu.Unlock()
		return ln.Close()
	}
	g.controlLn = ln
	if g.endpoints != nil {
		g.endpoints.record(ln.Addr(), true)
	}
	g.controlMu.Unlock()

	if g.tlsCfg != nil {
		ln = newTLSListener(ln, g.tlsCfg)
	}

	srv := &http.Server{
		Handler:           g.trustMiddleware(g.controlRouter()),
		ReadHeaderTimeout: 10 * time.Second,
	}
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// trustMiddleware 把连接层信任档位套到控制面 (DECISIONS D-24):
// ip 档查来源白名单; pinned 档再查 TLS 客户端证书指纹.
// open 档不拦截 (裸奔). 被拒一律 403 + 契约错误形状.
func (g *Gateway) trustMiddleware(next http.Handler) http.Handler {
	if g.cfg.TrustMode == TrustOpen {
		return next
	}
	ipCheck := g.cfg.TrustMode == TrustIP || !g.cfg.TrustedIPs.empty()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ipCheck && !g.cfg.TrustedIPs.contains(remoteIP(r.RemoteAddr)) {
			log.Warnf("[Cascade]", "control request from {0} rejected: source IP not trusted (trust={1})", r.RemoteAddr, g.cfg.TrustMode)
			writeErr(w, http.StatusForbidden, CodeForbidden, "source IP is not trusted")
			return
		}
		if g.cfg.TrustMode == TrustPinned {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 ||
				!fingerprintMatches(r.TLS.PeerCertificates[0].Raw, g.cfg.PinnedFingerprints) {
				log.Warnf("[Cascade]", "control request from {0} rejected: client certificate fingerprint not pinned", r.RemoteAddr)
				writeErr(w, http.StatusForbidden, CodeForbidden, "client certificate fingerprint is not pinned")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// controlRouter 契约 HTTP API (Cascade-Backend-v1.md :86-101,
// openapi cascade-backend-v1.yaml). 基路径 /v1.
func (g *Gateway) controlRouter() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", g.handleHealth)
	mux.HandleFunc("GET /v1/rooms", g.handleRooms)
	mux.HandleFunc("PUT /v1/sessions/{sessionID}/identity", g.handleIdentity)
	mux.HandleFunc("PUT /v1/sessions/{sessionID}/forwarded-state", g.handleForwardedState)
	mux.HandleFunc("POST /v1/sessions/{sessionID}/lobby-step", g.handleLobbyStep)
	mux.HandleFunc("GET /v1/sessions/{sessionID}/admission", g.handleSessionAdmission)
	mux.HandleFunc("POST /v1/sessions/{sessionID}/transfer-context", g.handleTransferContext)
	mux.HandleFunc("PUT /v1/sessions/{sessionID}/battleroom-guidance", g.handleBattleroomGuidance)
	mux.HandleFunc("POST /v1/rooms/create", g.handleCreateRoom)
	mux.HandleFunc("GET /v1/rooms/{code}", g.handleGetRoom)
	mux.HandleFunc("DELETE /v1/rooms/{code}", g.handleDeleteRoom)
	mux.HandleFunc("POST /v1/rooms/{code}/join-eligibility", g.handleRoomJoinEligibility)
	mux.HandleFunc("PUT /v1/rooms/{code}/settings", g.handleSettings)
	mux.HandleFunc("POST /v1/rooms/{code}/kick", g.handleKick)
	mux.HandleFunc("POST /v1/rooms/{code}/ban", g.handleBan)
	mux.HandleFunc("GET /v1/rooms/{code}/players", g.handlePlayers)
	mux.HandleFunc("GET /v1/rooms/{code}/mods", g.handleRoomMods)
	mux.HandleFunc("GET /v1/rooms/{code}/mods/{file}", g.handleRoomModFile)
	mux.HandleFunc("GET /v1/hosted-rooms", g.handleHostedCapacity)
	mux.HandleFunc("POST /v1/hosted-rooms", g.handleHostedCreate)
	mux.HandleFunc("GET /v1/hosted-rooms/{id}", g.handleHostedReservation)
	mux.HandleFunc("GET /v1/hosted-rooms/{id}/tunnel/{channel}", g.handleHostedTunnel)
	mux.HandleFunc("PUT /v1/hosted-rooms/{id}/admission", g.handleHostedAdmission)
	mux.HandleFunc("PUT /v1/hosted-rooms/{id}/visibility", g.handleHostedVisibility)
	mux.HandleFunc("DELETE /v1/hosted-rooms/{id}", g.handleHostedClose)
	// v1.11 竞赛托管房: 类型化操作流水线 + 在位续租 (既有托管鉴权/信任档不变)
	mux.HandleFunc("POST /v1/hosted-rooms/{id}/operations", g.handleHostedOperation)
	mux.HandleFunc("GET /v1/hosted-rooms/{id}/operations/{operationId}", g.handleHostedReceipt)
	mux.HandleFunc("POST /v1/hosted-rooms/{id}/renew", g.handleHostedRenew)
	// 竞赛托管子进程侧的开赛交接 (父 Manager → 子 Avalon, 同一套控制面)
	mux.HandleFunc("POST /v1/hosted-rooms/{id}/match/start", g.handleHostedMatchStart)
	return mux
}

// --- 核心三端点: health / rooms / sessions identity ---

func (g *Gateway) handleHealth(w http.ResponseWriter, r *http.Request) {
	// ready 判据 (DECISIONS D-21, 2026-11-04 修订): 游戏监听已建立;
	// 配置了 helper 时还须 helper 活着 (HelperReady 探针), 未配置维持现状.
	if !g.Ready() {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "game listener is not ready")
		return
	}
	if g.cfg.HelperReady != nil && !g.cfg.HelperReady() {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "external game helper is not ready")
		return
	}
	response := map[string]any{"backendId": g.cfg.BackendID, "status": "ready"}
	if r != nil && g.forwardingPeer(r.RemoteAddr, r.TLS) != "" {
		response["forwardedSession"] = "v1"
		response["admissionStatus"] = "v1"
		response["playerNavigation"] = "v1"
		if g.cfg.HostedRooms != nil {
			response["hostedIdentityBinding"] = "v1"
			if g.cfg.TrustMode == TrustPinned {
				response["hostedTunnel"] = "v1"
			}
		}
		if tournamentReceiverReady() {
			response["transferNamespaces"] = []string{"tournament"}
		}
		if global.Config.CascadeLobby {
			if global.Config.CascadeHostedCreatorID == "" {
				response["lobbyWorkflow"] = "v1"
			} else if global.Config.CascadeHostedCompetition == nil {
				response["hostedWorkflow"] = "v1"
			}
		}
	}
	if g.cfg.CommandCutover {
		response["playerCommandCatalog"] = previousPlayerCatalog
		response["playerCommandCatalogs"] = []string{cmd.PlayerCatalogDigest, previousPlayerCatalog}
	}
	writeJSON(w, http.StatusOK, response)
}

const previousPlayerCatalog = "456baf3198dc32b417c770903793867c55c1e63889e71c04b4368408a174833e"

func (g *Gateway) acceptsPlayerCommandCatalog(catalog string) bool {
	if g.cfg.CommandCutover {
		return catalog == cmd.PlayerCatalogDigest || catalog == previousPlayerCatalog
	}
	return catalog == ""
}

func (g *Gateway) handleRooms(w http.ResponseWriter, _ *http.Request) {
	summary, err := g.roomSummary(false)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backendId":                g.cfg.BackendID,
		"generatedAt":              time.Now().UTC(),
		"rooms":                    []*RoomSummary{summary},
		"exactRoomBinding":         true,
		"exactRoomInstanceBinding": true,
		"exactJumpRoomBinding":     true,
	})
}

// identityRequest PUT /v1/sessions/{sessionID}/identity 请求体
type identityRequest struct {
	Token                 string     `json:"token"`
	PlayerCommandCatalog  string     `json:"playerCommandCatalog,omitempty"`
	ExpectedRoomCode      string     `json:"expectedRoomCode,omitempty"`
	ExpectedRoomCreatedAt *time.Time `json:"expectedRoomCreatedAt,omitempty"`
	ExternalJoinType      string     `json:"externalJoinType,omitempty"`
}

// handleIdentity 契约 "Session state machine" 的绑定点 (:45-59, :99-101):
// 校验 JWT -> 会话存在性 -> jti 一次性消费 -> PENDING 迁移 BOUND.
//
// 有意修正（作者已批准，2026-11-04）: 任务文案"扣住首包"按契约落地为
// "160 放行、110 起门控" (DECISIONS D-18); 本端点成功返回前, 该会话的
// 注册与游戏流量一直被 Session.AllowPacket 拦在引擎之外.
func (g *Gateway) handleIdentity(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("sessionID")
	log.Debugf("[Cascade]", "identity bind requested")

	var req identityRequest
	if err := decodeBody(w, r, &req); err != nil {
		log.Warnf("[Cascade]", "identity bind refused: bad body")
		return
	}
	if req.Token == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "token is required")
		return
	}

	if !g.acceptsPlayerCommandCatalog(req.PlayerCommandCatalog) {
		writeErr(w, http.StatusBadRequest, CodeSessionIdentityInvalid, "incompatible player command catalog")
		return
	}

	if req.ExpectedRoomCode != "" && req.ExpectedRoomCode != g.cfg.RoomCode {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "selected room is absent")
		return
	}

	if req.ExpectedRoomCode != "" && req.ExternalJoinType == "" && req.ExpectedRoomCreatedAt == nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "an in-game jump requires the selected room creation time")
		return
	}
	if req.ExternalJoinType != "" {
		if req.ExpectedRoomCode == "" || (req.ExternalJoinType != "code" && req.ExternalJoinType != "lobby") {
			writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "published room and entry type are required")
			return
		}
		policy := global.Config.EffectiveExternalRoomAccess()
		if policy == "disabled" || (req.ExternalJoinType == "lobby" && policy != "code-and-lobby") {
			writeErr(w, http.StatusNotFound, CodeRoomNotFound, "selected published entry is unavailable")
			return
		}
	}

	if req.ExpectedRoomCreatedAt != nil {
		if req.ExpectedRoomCode == "" || req.ExpectedRoomCreatedAt.IsZero() {
			writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "a selected room instance must include a room code and creation time")
			return
		}
		current, err := defaultRoom()
		if err != nil || !current.CreatedAt.Equal(*req.ExpectedRoomCreatedAt) {
			writeErr(w, http.StatusNotFound, CodeRoomNotFound, "selected room instance is absent")
			return
		}
	}

	claims, err := g.verifier.Verify(req.Token, time.Now())
	if err != nil {
		log.Warnf("[Cascade]", "identity bind refused: token rejected")
		writeErr(w, http.StatusBadRequest, CodeSessionIdentityInvalid, err.Error())
		return
	}
	if claims.Sid != sessionID {
		log.Warnf("[Cascade]", "identity bind refused: session mismatch")
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "token sid does not match the session path")
		return
	}

	s := g.registry.Get(sessionID)
	if s == nil {
		log.Warnf("[Cascade]", "identity bind refused: session not found")
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "session is not pending")
		return
	}

	switch s.State() {
	case StateBound:
		// 幂等重试: 完全相同的身份 + jti 接受 (契约 :99-101)
		if s.Matches(claims.Sub, claims.Jti) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		log.Warnf("[Cascade]", "identity bind refused: session already bound")
		writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, "session already bound to a different identity")
		return
	case StateClosed:
		log.Warnf("[Cascade]", "identity bind refused: session closed")
		writeErr(w, http.StatusGone, CodeSessionExpired, "session is closed")
		return
	}

	// PENDING: 先消费 jti (一次性, 持久化), 再迁移状态
	if err := g.jti.Consume(claims.Jti, claims.Exp); err != nil {
		if errors.Is(err, ErrJtiReplayed) {
			log.Warnf("[Cascade]", "identity bind refused: token ID replayed")
			writeErr(w, http.StatusBadRequest, CodeSessionIdentityReplayed, "token ID already consumed")
			return
		}
		// 落盘失败不阻断 (内存账本仍保证进程内一次性, 见 JtiStore.Consume)
		log.Warnf("[Cascade]", "identity token ID store save failed")
	}
	if err := s.bind(claims.Sub, claims.Jti); err != nil {
		log.Warnf("[Cascade]", "identity bind failed")
		if errors.Is(err, ErrSessionConflict) {
			writeErr(w, http.StatusConflict, CodeSessionIdentityConflict, err.Error())
			return
		}
		writeErr(w, http.StatusGone, CodeSessionExpired, err.Error())
		return
	}

	log.Clog("[Cascade] identity bound")
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) handleBattleroomGuidance(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Locale string `json:"locale"`
	}
	if err := decodeBody(w, r, &request); err != nil {
		return
	}
	session := g.registry.Get(r.PathValue("sessionID"))
	if session == nil {
		writeErr(w, http.StatusNotFound, CodeSessionNotFound, "session not found")
		return
	}
	confirmed, err := session.queueBattleroomGuidance(request.Locale)
	switch {
	case err != nil:
		writeErr(w, http.StatusGone, CodeSessionExpired, "session is closed")
	case !confirmed:
		w.WriteHeader(http.StatusAccepted)
	default:
		w.Header().Set("Cascade-Room-Code", g.cfg.RoomCode)
		w.WriteHeader(http.StatusNoContent)
	}
}

// --- 房间门面 (最小可用, DECISIONS D-20) ---

// roomCreateRequest 对应 Cascade api.roomCreateRequest
type roomCreateRequest struct {
	Code       string `json:"code"`
	Title      string `json:"title"`
	MaxPlayers int    `json:"maxPlayers"`
}

func (g *Gateway) handleCreateRoom(w http.ResponseWriter, r *http.Request) {
	var req roomCreateRequest
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	addr := ""
	if ip := remoteIP(r.RemoteAddr); ip != nil {
		addr = ip.String()
	}
	summary, err := g.createRoom(req.Code, req.Title, req.MaxPlayers, addr)
	if err != nil {
		if errors.Is(err, ErrRoomConflict) {
			writeErr(w, http.StatusConflict, CodeRoomConflict, "single-room backend already owns a different room code")
			return
		}
		var denied *RoomDeniedError
		if errors.As(err, &denied) {
			// 插件准入否决 (ADR-0006): 复用信任拒绝的 403 FORBIDDEN 码,
			// 插件的可读理由进 message.
			writeErr(w, http.StatusForbidden, CodeForbidden, denied.Reason)
			return
		}
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, summary)
}

func (g *Gateway) handleGetRoom(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("code") != g.cfg.RoomCode {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "room is not owned by this backend")
		return
	}
	summary, err := g.roomSummary(true)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (g *Gateway) handleDeleteRoom(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("code") != g.cfg.RoomCode {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "room is not owned by this backend")
		return
	}
	// 单房间后端的唯一房间不可删 (DECISIONS D-20): 房间即服务器,
	// 上游亦无"删房间"语义.
	writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "single-room backend cannot delete its only room")
}

func (g *Gateway) handleRoomJoinEligibility(w http.ResponseWriter, r *http.Request) {
	var request struct {
		PlayerID              string     `json:"playerId"`
		PlayerName            *string    `json:"playerName"`
		ExpectedRoomCreatedAt *time.Time `json:"expectedRoomCreatedAt,omitempty"`
	}
	if err := decodeBody(w, r, &request); err != nil {
		return
	}
	if request.PlayerID == "" || request.PlayerName == nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "playerId and playerName are required")
		return
	}
	eligible, err := g.roomJoinEligible(r.PathValue("code"), request.PlayerID, *request.PlayerName, request.ExpectedRoomCreatedAt)
	switch {
	case errors.Is(err, ErrRoomNotFound):
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, err.Error())
	case err != nil:
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"eligible": eligible})
	}
}

func (g *Gateway) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("code") != g.cfg.RoomCode {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "room is not owned by this backend")
		return
	}
	var req RoomSettings
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	summary, err := g.applySettings(&req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, CodeInternalError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// playerActionRequest 对应 Cascade api.playerActionRequest
type playerActionRequest struct {
	PlayerID string `json:"playerId"`
}

func (g *Gateway) handleKick(w http.ResponseWriter, r *http.Request) {
	g.playerAction(w, r, g.kickPlayer)
}

func (g *Gateway) handleBan(w http.ResponseWriter, r *http.Request) {
	g.playerAction(w, r, g.banPlayer)
}

func (g *Gateway) playerAction(w http.ResponseWriter, r *http.Request, action func(code, playerID string) error) {
	var req playerActionRequest
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	if req.PlayerID == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "playerId is required")
		return
	}
	if err := action(r.PathValue("code"), req.PlayerID); err != nil {
		if errors.Is(err, ErrRoomNotFound) {
			writeErr(w, http.StatusNotFound, CodeRoomNotFound, "room is not owned by this backend")
			return
		}
		if errors.Is(err, ErrPlayerNotFound) {
			writeErr(w, http.StatusNotFound, CodeRoomNotFound, "player is not in the room")
			return
		}
		writeErr(w, http.StatusInternalServerError, CodeInternalError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) handlePlayers(w http.ResponseWriter, r *http.Request) {
	players, err := g.listPlayers(r.PathValue("code"))
	if err != nil {
		if errors.Is(err, ErrRoomNotFound) {
			writeErr(w, http.StatusNotFound, CodeRoomNotFound, "room is not owned by this backend")
			return
		}
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"players": players})
}

// --- 工具 ---

// decodeBody 读取不超过 1MB 的 JSON 请求体
func decodeBody(w http.ResponseWriter, r *http.Request, out any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "unreadable body")
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid JSON body")
		return err
	}
	return nil
}

// writeJSON 契约要求的 application/json 应答
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
}

// writeErr 契约错误形状 {"code","message"}
func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}
