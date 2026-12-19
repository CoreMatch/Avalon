package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/CoreMatch/Avalon/internal/data/bean"
	"github.com/CoreMatch/Avalon/internal/hosted"
)

func (g *Gateway) hostedManager(w http.ResponseWriter) *hosted.Manager {
	if g.cfg.HostedRooms == nil {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "hosted rooms are disabled")
	}
	return g.cfg.HostedRooms
}

func (g *Gateway) handleHostedCapacity(w http.ResponseWriter, _ *http.Request) {
	if manager := g.hostedManager(w); manager != nil {
		writeJSON(w, http.StatusOK, map[string]int{"available": manager.Available()})
	}
}

func (g *Gateway) handleHostedCreate(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	// v1.11: hostKind 缺省 player (请求体与 v1.10 完全同形), service 房携带
	// 预留即冻结的竞赛快照.
	var req struct {
		CreatorID         string                  `json:"creatorId"`
		ManagedVisibility bool                    `json:"managedVisibility"`
		RequestID         string                  `json:"requestId"`
		NativeServerUUID  string                  `json:"nativeServerUUID"`
		HostKind          string                  `json:"hostKind"`
		Competition       *bean.HostedCompetition `json:"competition"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	var routePeer string
	if g.cfg.TrustMode == TrustPinned && req.HostKind != hosted.HostKindService {
		routePeer = g.forwardingPeer(r.RemoteAddr, r.TLS)
	}
	reservation, err := manager.Reserve(hosted.ReserveRequest{
		RoutePeer:         routePeer,
		CreatorID:         req.CreatorID,
		ManagedVisibility: req.ManagedVisibility,
		RequestID:         req.RequestID,
		NativeServerUUID:  req.NativeServerUUID,
		HostKind:          req.HostKind,
		Competition:       req.Competition,
	})
	writeReservation(w, http.StatusAccepted, reservation, err)
}

// handleHostedOperation 提交一次类型化操作 (proposal → bound checks → 引擎迁移).
func (g *Gateway) handleHostedOperation(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	var req hosted.OperationRequest
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	receipt, err := manager.Submit(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeHostedError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, receipt)
}

// handleHostedReceipt 读取一条操作回执 —— 控制面不确定结果 (超时/连接重置/
// 引擎调用后崩溃) 的唯一裁决口.
func (g *Gateway) handleHostedReceipt(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	receipt, err := manager.Receipt(r.PathValue("id"), r.PathValue("operationId"))
	if err != nil {
		writeHostedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, receipt)
}

// handleHostedRenew 竞赛房在位续租: 只延长 expiresAt, 绝不移动房间状态.
func (g *Gateway) handleHostedRenew(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	var req struct {
		GrantVersion int `json:"grantVersion"`
		LeaseSeconds int `json:"leaseSeconds"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	expires, err := manager.Renew(r.PathValue("id"), req.GrantVersion, req.LeaseSeconds)
	if err != nil {
		writeHostedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"renewsUntil": expires.UTC().Format(time.RFC3339)})
}

func writeHostedError(w http.ResponseWriter, err error) {
	var apiErr *hosted.APIError
	switch {
	case errors.As(err, &apiErr):
	case errors.Is(err, hosted.ErrNotFound):
		writeErr(w, http.StatusNotFound, hosted.CodeReservationNotFound, "hosted room reservation not found")
		return
	case errors.Is(err, hosted.ErrConflict):
		writeErr(w, http.StatusConflict, CodeRoomConflict, "hosted room reservation conflicts with this operation")
		return
	case errors.Is(err, hosted.ErrInvalid):
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "a valid operation body is required")
		return
	default:
		writeErr(w, http.StatusInternalServerError, CodeInternalError, "could not manage hosted room operation")
		return
	}
	status := http.StatusBadRequest
	switch apiErr.Code {
	case hosted.CodeReservationNotFound, hosted.CodeOperationNotFound:
		status = http.StatusNotFound
	case hosted.CodeGenerationMismatch, hosted.CodeGrantRevoked, hosted.CodeRevisionStale, hosted.CodeOperationIdConflict:
		status = http.StatusConflict
	case hosted.CodeInternalError:
		status = http.StatusInternalServerError
	}
	writeErr(w, status, apiErr.Code, apiErr.Message)
}

func (g *Gateway) handleHostedReservation(w http.ResponseWriter, r *http.Request) {
	if manager := g.hostedManager(w); manager != nil {
		reservation, err := manager.Reservation(r.PathValue("id"))
		writeReservation(w, http.StatusOK, reservation, err)
	}
}

func (g *Gateway) handleHostedAdmission(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	var req struct {
		CreatorID string `json:"creatorId"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	reservation, err := manager.Activate(r.PathValue("id"), req.CreatorID)
	writeReservation(w, http.StatusOK, reservation, err)
}

func (g *Gateway) handleHostedVisibility(w http.ResponseWriter, r *http.Request) {
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	var req struct {
		CreatorID     string    `json:"creatorId"`
		RoomCreatedAt time.Time `json:"roomCreatedAt"`
		Listed        *bool     `json:"listed"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || req.CreatorID == "" ||
		len(req.CreatorID) > 128 || req.RoomCreatedAt.IsZero() || req.Listed == nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "creator, room generation and visibility are required")
		return
	}
	if err := manager.SetListed(r.PathValue("id"), req.CreatorID, req.RoomCreatedAt, *req.Listed); err != nil {
		writeHostedError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) handleHostedClose(w http.ResponseWriter, r *http.Request) {
	if manager := g.hostedManager(w); manager != nil {
		manager.Close(r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeReservation(w http.ResponseWriter, status int, reservation hosted.Reservation, err error) {
	var apiErr *hosted.APIError
	switch {
	case err == nil:
		writeJSON(w, status, reservation)
	case errors.As(err, &apiErr):
		// 竞赛快照校验/绑定失败走契约错误信封 ({"code","message"})
		code := http.StatusBadRequest
		if apiErr.Code == hosted.CodeInternalError {
			code = http.StatusInternalServerError
		}
		writeErr(w, code, apiErr.Code, apiErr.Message)
	case errors.Is(err, hosted.ErrInvalid):
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, err.Error())
	case errors.Is(err, hosted.ErrNotFound):
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, err.Error())
	case errors.Is(err, hosted.ErrFull), errors.Is(err, hosted.ErrConflict):
		writeErr(w, http.StatusConflict, CodeRoomConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, CodeInternalError, "could not manage hosted room")
	}
}
