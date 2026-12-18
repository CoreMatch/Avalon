package standalonegyllir

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type Config struct {
	APIURL      string           `json:"apiURL"`
	CoreURL     string           `json:"coreURL"`
	Issuer      string           `json:"issuer"`
	Deployment  string           `json:"deployment"`
	ClientID    string           `json:"clientID"`
	Lobby       string           `json:"lobby"`
	Host        string           `json:"host"`
	Port        int              `json:"port"`
	Certificate string           `json:"certificate"`
	PrivateKey  string           `json:"privateKey"`
	Projection  ProjectionConfig `json:"projection"`
}

type Identity struct {
	ID   string
	Name string
}

type selection struct {
	Version int    `json:"v"`
	Type    string `json:"type"`
	Lobby   string `json:"lobby_id"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
}

type proof struct {
	Deployment string `json:"deployment_id"`
	Attempt    string `json:"attempt_id"`
	Digest     string `json:"challenge_digest"`
}

type verifier interface {
	register(context.Context, selection, proof) (time.Time, error)
	consume(context.Context, proof) (*Identity, error)
}

type Admission struct {
	config    Config
	tls       *tls.Config
	api       verifier
	key       [32]byte
	listening atomic.Bool
	room      func() RoomObservation
}

var active atomic.Pointer[Admission]

func SetDefault(a *Admission) { active.Store(a) }
func Default() *Admission     { return active.Load() }

var (
	lobbyPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	issuerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	dnsLabel      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func validHost(host string) bool {
	if len(host) > 253 || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func New(c Config, secret string, key []byte) (*Admission, error) {
	c.Host = normalizeHost(c.Host)
	if !validHost(c.Host) || c.Port < 1 || c.Port > 65535 ||
		!lobbyPattern.MatchString(c.Lobby) || !issuerPattern.MatchString(c.Issuer) ||
		c.Deployment == "" || len(c.Deployment) > 64 || strings.TrimSpace(c.Deployment) != c.Deployment ||
		c.ClientID == "" || secret == "" || len(key) != 32 {
		return nil, errors.New("invalid standalone Gyllir configuration")
	}
	api, err := newAPI(c, secret)
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(c.Certificate, c.PrivateKey)
	if err != nil {
		return nil, err
	}
	return &Admission{
		config: c, api: api, key: [32]byte(key),
		tls: &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true,
		},
	}, nil
}

type peekedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c peekedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// Accept returns the socket that carries native frames and the verified identity,
// when present. The caller owns the original socket on error.
func (a *Admission) Accept(ctx context.Context, conn net.Conn) (net.Conn, *Identity, error) {
	unblock := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer unblock()

	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, nil, err
	}
	stream := peekedConn{Conn: conn, reader: bufio.NewReaderSize(conn, 32)}
	first, err := stream.reader.Peek(1)
	if err != nil {
		return nil, nil, err
	}
	switch first[0] {
	case 0, 1, 2, 3:
		return stream, nil, conn.SetDeadline(time.Time{})
	case 0x16:
		secure := tls.Server(stream, a.tls)
		if err := secure.HandshakeContext(ctx); err != nil {
			return nil, nil, err
		}
		identity, err := a.verify(ctx, secure)
		if err != nil {
			return nil, nil, err
		}
		return secure, identity, conn.SetDeadline(time.Time{})
	default:
		return nil, nil, errors.New("unrecognized game protocol")
	}
}

func readSelection(r io.Reader) (selection, error) {
	var lenBytes [4]byte
	if _, err := io.ReadFull(r, lenBytes[:]); err != nil {
		return selection{}, err
	}
	size := binary.BigEndian.Uint32(lenBytes[:])
	if size == 0 || size > 4096 {
		return selection{}, errors.New("invalid game control length")
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return selection{}, err
	}
	if !utf8.Valid(body) {
		return selection{}, errors.New("invalid game control encoding")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var hello selection
	fields := map[string]any{"v": &hello.Version, "type": &hello.Type, "lobby_id": &hello.Lobby, "host": &hello.Host, "port": &hello.Port}
	badHello := errors.New("invalid standalone game hello")
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return selection{}, badHello
	}
	for dec.More() {
		token, err := dec.Token()
		field, _ := token.(string)
		target := fields[field]
		if err != nil || target == nil || dec.Decode(target) != nil {
			return selection{}, badHello
		}
		delete(fields, field)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return selection{}, badHello
	}
	if _, err := dec.Token(); err != io.EOF || hello.Version != 2 || hello.Type != "hello" {
		return selection{}, badHello
	}
	return hello, nil
}

func writeFrame(w io.Writer, fields map[string]any) error {
	fields["v"] = 2
	body, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	frame = append(frame, body...)
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

func reject(conn net.Conn, code string) (*Identity, error) {
	_ = writeFrame(conn, map[string]any{"type": "error", "code": code})
	return nil, errors.New(code)
}

func (a *Admission) verify(ctx context.Context, conn net.Conn) (*Identity, error) {
	hello, err := readSelection(conn)
	if err != nil {
		return reject(conn, "rw_request_invalid")
	}
	if hello.Lobby != a.config.Lobby || normalizeHost(hello.Host) != a.config.Host || hello.Port != a.config.Port || !a.canJoin() {
		return reject(conn, "rw_selection_invalid")
	}
	hello.Host = a.config.Host
	var id, challenge [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return reject(conn, "rw_dependency_unavailable")
	}
	if _, err := rand.Read(challenge[:]); err != nil {
		return reject(conn, "rw_dependency_unavailable")
	}
	encode := base64.RawURLEncoding.EncodeToString
	digest := sha256.Sum256(challenge[:])
	attempt := proof{Deployment: a.config.Deployment, Attempt: encode(id[:]), Digest: encode(digest[:])}
	expiry := time.Now().Add(30 * time.Second)
	if err := conn.SetDeadline(expiry); err != nil {
		return nil, err
	}
	registerCtx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	remoteExpiry, err := a.api.register(registerCtx, hello, attempt)
	if err != nil {
		return reject(conn, decisionCode(err))
	}
	if remoteExpiry.Before(expiry) {
		expiry = remoteExpiry
	}
	if !time.Now().Before(expiry) {
		return reject(conn, "rw_attempt_expired")
	}
	if err := conn.SetDeadline(expiry); err != nil {
		return nil, err
	}
	proofCtx, done := context.WithDeadline(registerCtx, expiry)
	defer done()
	if err := writeFrame(conn, map[string]any{"type": "challenge", "attempt_id": attempt.Attempt,
		"challenge": encode(challenge[:]), "expires_at": expiry.UTC().Format(time.RFC3339Nano)}); err != nil {
		return nil, err
	}
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		identity, err := a.api.consume(proofCtx, attempt)
		if proofCtx.Err() != nil {
			return reject(conn, "rw_attempt_expired")
		}
		if err != nil {
			return reject(conn, decisionCode(err))
		}
		if identity != nil {
			if !a.canJoin() {
				return reject(conn, "rw_selection_invalid")
			}
			identity.ID = a.effectiveID(identity.ID)
			err := writeFrame(conn, map[string]any{"type": "ready", "attempt_id": attempt.Attempt, "transfer_ports": []int{}})
			return identity, err
		}
		select {
		case <-poll.C:
		case <-proofCtx.Done():
			return reject(conn, "rw_attempt_expired")
		}
	}
}

func (a *Admission) canJoin() bool {
	room := a.room()
	return room.Open && !room.InGame && room.Players < room.Capacity
}
