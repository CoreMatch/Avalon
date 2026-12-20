package standalonegyllir

import (
	"bufio"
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
	"sync"
	"sync/atomic"
	"time"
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

	// PublisherID is the stable publisher identity registered with Gyllir.
	// Empty defaults to Deployment.
	PublisherID string `json:"publisherID,omitempty"`
	// Mode selects the Gyllir destination mode: "enhanced" (default) or
	// "normal".
	Mode string `json:"mode,omitempty"`
	// Access selects the directory AccessPolicy: "public" (default),
	// "code-only" or "code-and-lobby". Hidden or password-protected rooms
	// always publish as "code-only".
	Access string `json:"access,omitempty"`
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
	secret    string
	tls       *tls.Config
	api       verifier
	key       [32]byte
	listening atomic.Bool
	room      func() RoomObservation
	publisher *Publisher

	// currentDestination/currentGeneration are published by the publisher
	// loop so Normal selection binding can reject stale generations.
	destinationMu      sync.RWMutex
	currentDestination string
	currentGeneration  string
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

func validGenerationText(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return false
		}
	}
	return true
}

func validRegisterResult(result destinationRegisterResult, cfg Config) bool {
	return validDestination(result.Destination) && validGenerationText(result.Generation) &&
		result.PublicEntry == cfg.Lobby && result.Host == cfg.Host && result.Port == cfg.Port &&
		result.Mode == "enhanced" && result.Build == gameVersion && result.TransportRevision == 3
}

func New(c Config, secret string, key []byte) (*Admission, error) {
	c.Host = normalizeHost(c.Host)
	if c.PublisherID == "" {
		c.PublisherID = c.Deployment
	}
	if c.Mode == "" {
		c.Mode = "enhanced"
	}
	if c.Access == "" {
		c.Access = "public"
	}
	if !validHost(c.Host) || c.Port < 1 || c.Port > 65535 ||
		!lobbyPattern.MatchString(c.Lobby) || !issuerPattern.MatchString(c.Issuer) ||
		c.Deployment == "" || len(c.Deployment) > 64 || strings.TrimSpace(c.Deployment) != c.Deployment ||
		c.ClientID == "" || secret == "" || len(key) != 32 ||
		len(c.PublisherID) > 64 || strings.TrimSpace(c.PublisherID) != c.PublisherID ||
		(c.Mode != "normal" && c.Mode != "enhanced") ||
		(c.Access != "public" && c.Access != "code-only" && c.Access != "code-and-lobby") {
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
		config: c, secret: secret, api: api, key: [32]byte(key),
		tls: &tls.Config{
			MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true,
		},
	}, nil
}

func (a *Admission) setCurrentDestination(destination, generation string) {
	a.destinationMu.Lock()
	a.currentDestination, a.currentGeneration = destination, generation
	a.destinationMu.Unlock()
}

func (a *Admission) currentDestinationIdentity() (string, string) {
	a.destinationMu.RLock()
	defer a.destinationMu.RUnlock()
	return a.currentDestination, a.currentGeneration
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

func writeFrame(w io.Writer, version int, fields map[string]any) error {
	fields["v"] = version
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

func reject(conn net.Conn, version int, code string) (*Identity, error) {
	_ = writeFrame(conn, version, map[string]any{"type": "error", "code": code})
	return nil, errors.New(code)
}

func (a *Admission) verify(ctx context.Context, conn net.Conn) (*Identity, error) {
	version, helloV2, helloV3, err := readHello(conn)
	if err != nil {
		var versionErr *helloVersionError
		if errors.As(err, &versionErr) {
			return reject(conn, versionErr.version, "rw_selection_invalid")
		}
		return reject(conn, 2, "rw_request_invalid")
	}
	if version == 2 {
		return a.verifyV2(ctx, conn, helloV2)
	}
	return a.verifyV3(ctx, conn, helloV3)
}

func (a *Admission) verifyV2(ctx context.Context, conn net.Conn, hello selection) (*Identity, error) {
	if hello.Lobby != a.config.Lobby || normalizeHost(hello.Host) != a.config.Host || hello.Port != a.config.Port || !a.canJoin() {
		return reject(conn, 2, "rw_selection_invalid")
	}
	hello.Host = a.config.Host
	var id, challenge [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return reject(conn, 2, "rw_dependency_unavailable")
	}
	if _, err := rand.Read(challenge[:]); err != nil {
		return reject(conn, 2, "rw_dependency_unavailable")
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
		return reject(conn, 2, decisionCode(err))
	}
	if remoteExpiry.Before(expiry) {
		expiry = remoteExpiry
	}
	if !time.Now().Before(expiry) {
		return reject(conn, 2, "rw_attempt_expired")
	}
	if err := conn.SetDeadline(expiry); err != nil {
		return nil, err
	}
	proofCtx, done := context.WithDeadline(registerCtx, expiry)
	defer done()
	if err := writeFrame(conn, 2, map[string]any{"type": "challenge", "attempt_id": attempt.Attempt,
		"challenge": encode(challenge[:]), "expires_at": expiry.UTC().Format(time.RFC3339Nano)}); err != nil {
		return nil, err
	}
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		identity, err := a.api.consume(proofCtx, attempt)
		if proofCtx.Err() != nil {
			return reject(conn, 2, "rw_attempt_expired")
		}
		if err != nil {
			return reject(conn, 2, decisionCode(err))
		}
		if identity != nil {
			if !a.canJoin() {
				return reject(conn, 2, "rw_selection_invalid")
			}
			identity.ID = a.effectiveID(identity.ID)
			err := writeFrame(conn, 2, map[string]any{"type": "ready", "attempt_id": attempt.Attempt, "transfer_ports": []int{}})
			return identity, err
		}
		select {
		case <-poll.C:
		case <-proofCtx.Done():
			return reject(conn, 2, "rw_attempt_expired")
		}
	}
}

func (a *Admission) verifyV3(ctx context.Context, conn net.Conn, hello destinationHello) (*Identity, error) {
	if normalizeHost(hello.Host) != a.config.Host || hello.Port != a.config.Port ||
		hello.PublicEntry != a.config.Lobby || !a.canJoin() {
		return reject(conn, 3, "rw_selection_invalid")
	}
	raw, ok := a.api.(*api)
	if !ok || raw == nil {
		return reject(conn, 3, "rw_dependency_unavailable")
	}
	var id, challenge [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return reject(conn, 3, "rw_dependency_unavailable")
	}
	if _, err := rand.Read(challenge[:]); err != nil {
		return reject(conn, 3, "rw_dependency_unavailable")
	}
	encode := base64.RawURLEncoding.EncodeToString
	digest := sha256.Sum256(challenge[:])
	attemptID := encode(id[:])
	digestText := encode(digest[:])
	registerBody := destinationRegisterBody{
		RequestID:         newRequestID(),
		Verification:      3,
		AttemptID:         attemptID,
		ChallengeDigest:   digestText,
		PublicEntry:       a.config.Lobby,
		Host:              a.config.Host,
		Port:              a.config.Port,
		Build:             gameVersion,
		Mode:              "enhanced",
		Selection:         hello.Selection,
		TransferReference: hello.TransferReference,
		PreviousAttemptID: hello.PreviousAttemptID,
	}
	expiry := time.Now().Add(30 * time.Second)
	if err := conn.SetDeadline(expiry); err != nil {
		return nil, err
	}
	registerCtx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	remoteExpiry, err := raw.registerV3(registerCtx, registerBody)
	if err != nil {
		return reject(conn, 3, decisionCode(err))
	}
	if !validRegisterResult(remoteExpiry, a.config) {
		return reject(conn, 3, "rw_dependency_unavailable")
	}
	destination, generation := a.currentDestinationIdentity()
	if destination == "" || generation == "" ||
		remoteExpiry.Destination != destination || remoteExpiry.Generation != generation {
		return reject(conn, 3, "rw_selection_invalid")
	}
	if remoteExpiry.Expires.Before(expiry) {
		expiry = remoteExpiry.Expires
	}
	if !time.Now().Before(expiry) {
		return reject(conn, 3, "rw_attempt_expired")
	}
	if err := conn.SetDeadline(expiry); err != nil {
		return nil, err
	}
	proofCtx, done := context.WithDeadline(registerCtx, expiry)
	defer done()
	if err := writeFrame(conn, 3, map[string]any{"type": "challenge", "attempt_id": attemptID,
		"challenge": encode(challenge[:]), "expires_at": expiry.UTC().Format(time.RFC3339Nano)}); err != nil {
		return nil, err
	}
	proofBody := destinationProofBody{
		Verification: 3,
		Attempt:      attemptID,
		Digest:       digestText,
		PublicEntry:  a.config.Lobby,
		Host:         a.config.Host,
		Port:         a.config.Port,
	}
	poll := time.NewTicker(200 * time.Millisecond)
	defer poll.Stop()
	for {
		identity, ports, err := raw.consumeV3(proofCtx, proofBody, attemptID)
		if proofCtx.Err() != nil {
			return reject(conn, 3, "rw_attempt_expired")
		}
		if err != nil {
			return reject(conn, 3, decisionCode(err))
		}
		if identity != nil {
			if !a.canJoin() {
				return reject(conn, 3, "rw_selection_invalid")
			}
			identity.ID = a.effectiveID(identity.ID)
			if ports == nil {
				ports = []int{}
			}
			err := writeFrame(conn, 3, map[string]any{"type": "ready", "attempt_id": attemptID, "transfer_ports": ports})
			return identity, err
		}
		select {
		case <-poll.C:
		case <-proofCtx.Done():
			return reject(conn, 3, "rw_attempt_expired")
		}
	}
}

func (a *Admission) canJoin() bool {
	room := a.room()
	return room.Open && !room.InGame && room.Players < room.Capacity
}
