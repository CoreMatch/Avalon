package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/CoreMatch/Avalon/internal/hosted"
)

func TestHostedReservationRoutes(t *testing.T) {
	manager := hosted.NewManager(1, func(ctx context.Context, spec hosted.LaunchSpec, ready func(hosted.ReadyRoom)) error {
		ready(hosted.ReadyRoom{BackendID: spec.ID})
		<-ctx.Done()
		return nil
	})
	t.Cleanup(manager.Stop)
	g := &Gateway{cfg: Config{HostedRooms: manager}}
	router := g.controlRouter()
	call := func(method, path, body string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		if response.Code != expected {
			t.Fatalf("%s %s returned %d: %s", method, path, response.Code, response.Body)
		}
		return response
	}
	const root = "/v1/hosted-rooms"
	const create = `{"creatorId":"creator","requestId":"request"}`
	var reservation hosted.Reservation
	if err := json.Unmarshal(call(http.MethodPost, root, create, http.StatusAccepted).Body.Bytes(), &reservation); err != nil {
		t.Fatal(err)
	}
	if reservation.ID == "" {
		t.Fatal("missing reservation ID")
	}
	path := root + "/" + reservation.ID
	call(http.MethodGet, path, "", http.StatusOK)
	call(http.MethodPost, root, create, http.StatusAccepted)
	call(http.MethodPost, root, `{"creatorId":"guest","requestId":"second"}`, http.StatusConflict)
	call(http.MethodDelete, path, "", http.StatusNoContent)
	call(http.MethodGet, path, "", http.StatusOK)
}
