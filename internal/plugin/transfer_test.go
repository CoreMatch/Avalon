package plugin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestTournamentTransferOnlyReachesGrantedReceiver(t *testing.T) {
	secret := []byte("fixture-secret-for-transfer-tests")
	var calls atomic.Int32
	var mismatch atomic.Bool
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		ts, err := strconv.ParseInt(r.Header.Get(headerTimestamp), 10, 64)
		if err != nil || r.Header.Get(headerSignature) != signBody(secret, ts, body) ||
			r.Method != http.MethodPost || r.URL.Path != "/v1/transfers/context" {
			t.Error("callback is not signed for the directed endpoint")
		}
		var input TournamentTransfer
		if err := json.Unmarshal(body, &input); err != nil || input.Fixture != "round-3" || input.Team != "red" {
			t.Errorf("wrong context: %+v %v", input, err)
		}
		if mismatch.Load() {
			input.DeliveryID = "unrelated-session"
		}
		payload, _ := json.Marshal(map[string]any{"deliveryId": input.DeliveryID, "accepted": true})
		now := time.Now().Unix()
		w.Header().Set(headerTimestamp, strconv.FormatInt(now, 10))
		w.Header().Set(headerSignature, signBody(secret, now, payload))
		_, _ = w.Write(payload)
	}))
	t.Cleanup(endpoint.Close)
	h := &Hub{cfg: NewConfig(), client: endpoint.Client()}
	receiver := &Plugin{
		hub: h, ready: true, secrets: [][]byte{secret}, entry: Entry{BaseURL: endpoint.URL},
		manifest: &Manifest{TransferNamespaces: []string{"tournament"}},
	}
	h.plugins = []*Plugin{receiver}
	input := TournamentTransfer{DeliveryID: "fresh-session", Namespace: "tournament", Fixture: "round-3", Team: "red"}
	if h.TournamentReceiverReady() || h.DeliverTournamentTransfer(context.Background(), input) == nil || calls.Load() != 0 {
		t.Fatal("manifest alone granted transfer access")
	}
	receiver.entry.TransferNamespaces = []string{"tournament"}
	if !h.TournamentReceiverReady() || h.DeliverTournamentTransfer(context.Background(), input) != nil || calls.Load() != 1 {
		t.Fatal("granted plugin did not acknowledge context")
	}
	mismatch.Store(true)
	if h.DeliverTournamentTransfer(context.Background(), input) == nil {
		t.Fatal("acknowledgement for another delivery was accepted")
	}
}
