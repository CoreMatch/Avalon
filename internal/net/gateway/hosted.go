package gateway

import (
	"errors"
	"net/http"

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
	var req struct {
		CreatorID string `json:"creatorId"`
		RequestID string `json:"requestId"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return
	}
	reservation, err := manager.Reserve(req.CreatorID, req.RequestID)
	writeReservation(w, http.StatusAccepted, reservation, err)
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

func (g *Gateway) handleHostedClose(w http.ResponseWriter, r *http.Request) {
	if manager := g.hostedManager(w); manager != nil {
		manager.Close(r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeReservation(w http.ResponseWriter, status int, reservation hosted.Reservation, err error) {
	switch {
	case err == nil:
		writeJSON(w, status, reservation)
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
