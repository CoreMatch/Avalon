package standalonesignin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var current atomic.Pointer[Service]

func Default() *Service           { return current.Load() }
func SetDefault(service *Service) { current.Store(service) }

type Service struct {
	core  *coreClient
	dir   string
	mu    sync.Mutex
	next  map[string]time.Time
	slots chan struct{}
}

func New(base, id, secret, dir string) (*Service, error) {
	client, err := newCoreClient(base, id, secret)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Service{core: client, dir: dir, next: make(map[string]time.Time), slots: make(chan struct{}, 8)}, nil
}

var ErrBusy = errors.New("sign-in attempts are temporarily limited")

func (s *Service) SignIn(ctx context.Context, gameID, address, name, identifier, password string, claim bool) (string, error) {
	if gameID == "" || len(gameID) > 128 || len(identifier) == 0 || len(identifier) > 254 || len(password) == 0 || len(password) > 256 ||
		(claim && (len(password) < 6 || name == "" || len(name) > 128)) {
		return "", ErrRefused
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return "", ErrBusy
	}
	if !s.allow(gameID, address) {
		return "", ErrBusy
	}
	path := s.bindingPath(gameID)
	prior, err := readLink(path)
	if err != nil {
		return "", err
	}
	if claim && prior != "" {
		return "", ErrRefused
	}
	var id string
	if claim {
		id, err = s.core.claim(ctx, identifier, name, password)
	} else {
		id, err = s.core.verify(ctx, identifier, password)
	}
	if err != nil {
		return "", err
	}
	if prior != "" && prior != id {
		return "", ErrRefused
	}
	active, err := s.core.active(ctx, id)
	if err != nil {
		return "", err
	}
	if !active || ctx.Err() != nil {
		return "", ErrRefused
	}
	if prior == "" {
		if err = s.bind(path, id); err != nil {
			return "", err
		}
	}
	return id, nil
}

func (s *Service) Active(ctx context.Context, id string) (bool, error) { return s.core.active(ctx, id) }

func (s *Service) allow(gameID, address string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, deadline := range s.next {
		if !deadline.After(now) {
			delete(s.next, key)
		}
	}
	player, source := "player:"+gameID, "address:"+address
	if len(s.next) >= 4096 || s.next[player].After(now) || s.next[source].After(now) {
		return false
	}
	s.next[player], s.next[source] = now.Add(3*time.Second), now.Add(3*time.Second)
	return true
}

func (s *Service) bindingPath(gameID string) string {
	hash := sha256.Sum256([]byte(gameID))
	return filepath.Join(s.dir, hex.EncodeToString(hash[:]))
}

func readLink(path string) (string, error) {
	bytes, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(bytes))
	if !accountID.MatchString(id) {
		return "", errors.New("invalid local game identifier link")
	}
	return id, nil
}

// Commit an immutable link without ever overwriting an existing account.
func (s *Service) bind(path, id string) error {
	f, err := os.CreateTemp(s.dir, ".binding-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(id)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Link(f.Name(), path); err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	current, err := readLink(path)
	if err != nil {
		return err
	}
	if current != id {
		return ErrRefused
	}
	return nil
}
