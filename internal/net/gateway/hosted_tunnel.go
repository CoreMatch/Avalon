package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const hostedTunnelProtocol = "cascade-hosted-v1"

func (g *Gateway) handleHostedTunnel(w http.ResponseWriter, r *http.Request) {
	peer := g.forwardingPeer(r.RemoteAddr, r.TLS)
	if g.cfg.TrustMode != TrustPinned || peer == "" {
		writeErr(w, http.StatusForbidden, CodeForbidden, "pinned hosted manager peer required")
		return
	}
	manager := g.hostedManager(w)
	if manager == nil {
		return
	}
	createdAt, err := time.Parse(time.RFC3339Nano, r.Header.Get("X-Cascade-Room-Created-At"))
	channel := r.PathValue("channel")
	if err != nil || (channel != "game" && channel != "control") ||
		r.ProtoMajor != 1 || r.ContentLength != 0 || len(r.TransferEncoding) != 0 ||
		!strings.EqualFold(r.Header.Get("Upgrade"), hostedTunnelProtocol) ||
		!strings.EqualFold(r.Header.Get("Connection"), "upgrade") {
		writeErr(w, http.StatusBadRequest, CodeInvalidRequest, "invalid hosted tunnel request")
		return
	}
	room, lifetime, err := manager.RoomRoute(r.PathValue("id"), peer, createdAt)
	if err != nil {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "hosted route unavailable")
		return
	}
	address := room.GameAddress
	if channel == "control" {
		target, err := url.Parse(room.ControlURL)
		if err != nil || target.Scheme != "http" || target.User != nil || target.Path != "" || target.RawQuery != "" || target.Fragment != "" {
			writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "invalid hosted room endpoint")
			return
		}
		address = target.Host
	}
	host, portText, err := net.SplitHostPort(address)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	if err != nil || portErr != nil || host != "127.0.0.1" || port == 0 {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "invalid hosted room endpoint")
		return
	}

	dialer := &net.Dialer{Timeout: 3 * time.Second}
	child, err := dialer.DialContext(r.Context(), "tcp", address)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "hosted room endpoint unavailable")
		return
	}
	defer child.Close()
	if lifetime.Err() != nil {
		writeErr(w, http.StatusNotFound, CodeRoomNotFound, "hosted route unavailable")
		return
	}
	client, stream, err := http.NewResponseController(w).Hijack()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, CodeBackendNotReady, "hosted tunnel upgrade unavailable")
		return
	}
	defer client.Close()
	stop := context.AfterFunc(lifetime, func() {
		_ = client.Close()
		_ = child.Close()
	})
	defer stop()
	_ = client.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := stream.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + hostedTunnelProtocol + "\r\n\r\n"); err != nil {
		return
	}
	if err := stream.Flush(); err != nil {
		return
	}
	_ = client.SetWriteDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(child, stream.Reader)
		_ = child.Close()
		close(done)
	}()
	_, _ = io.Copy(client, child)
	_ = client.Close()
	<-done
}
