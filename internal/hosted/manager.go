// Package hosted owns reservations for Avalon instances started on demand.
package hosted

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/CoreMatch/Avalon/internal/util/log"
)

var (
	ErrFull     = errors.New("no hosted room capacity")
	ErrConflict = errors.New("hosted room reservation conflicts with an existing request")
	ErrNotFound = errors.New("hosted room reservation not found")
	ErrInvalid  = errors.New("a valid creator and request ID are required")
)

type ReadyRoom struct {
	BackendID   string    `json:"backendId"`
	RoomCode    string    `json:"roomCode"`
	GameAddress string    `json:"gameAddress"`
	ControlURL  string    `json:"controlUrl"`
	CreatedAt   time.Time `json:"createdAt"`
}

type Reservation struct {
	ID    string     `json:"id"`
	State string     `json:"state"`
	Room  *ReadyRoom `json:"room,omitempty"`
}

type Launch func(ctx context.Context, id, creatorID string, ready func(ReadyRoom)) error

type entry struct {
	view    Reservation
	creator string
	request string
	cancel  context.CancelFunc
	expiry  *time.Timer
}

type Manager struct {
	ctx       context.Context
	cancel    context.CancelFunc
	limit     int
	active    int
	launch    Launch
	mu        sync.Mutex
	entries   map[string]*entry
	byRequest map[string]*entry
	running   sync.WaitGroup
}

func NewManager(limit int, launch Launch) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{ctx: ctx, cancel: cancel, limit: limit, launch: launch, entries: make(map[string]*entry), byRequest: make(map[string]*entry)}
}

func (m *Manager) Available() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return 0
	}
	return m.limit - m.active
}

func (m *Manager) Reserve(creator, request string) (Reservation, error) {
	if !validID(creator) || !validID(request) {
		return Reservation{}, ErrInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior := m.byRequest[request]; prior != nil {
		if prior.creator != creator {
			return Reservation{}, ErrConflict
		}
		return prior.view, nil
	}
	for _, item := range m.entries {
		if item.creator == creator && item.view.State != "closed" && item.view.State != "failed" {
			return Reservation{}, ErrConflict
		}
	}
	if m.active >= m.limit || m.ctx.Err() != nil {
		return Reservation{}, ErrFull
	}
	ctx, cancel := context.WithCancel(m.ctx)
	item := &entry{view: Reservation{ID: rand.Text(), State: "starting"}, creator: creator, request: request, cancel: cancel}
	m.entries[item.view.ID], m.byRequest[request] = item, item
	m.active++
	item.expiry = time.AfterFunc(90*time.Second, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if item.view.State == "starting" || item.view.State == "ready" {
			m.close(item)
		}
	})
	m.running.Go(func() { m.run(ctx, item) })
	return item.view, nil
}

func validID(value string) bool {
	return value != "" && len(value) <= 128 && !strings.ContainsAny(value, " \t\r\n")
}

func (m *Manager) run(ctx context.Context, item *entry) {
	defer item.cancel()
	err := m.launch(ctx, item.view.ID, item.creator, func(room ReadyRoom) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if item.view.State == "starting" {
			item.view.State = "ready"
			item.view.Room = &room
		}
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	item.expiry.Stop()
	item.view.Room = nil
	if err != nil && ctx.Err() == nil {
		item.view.State = "failed"
		log.Errorf("[HostedRooms]", "room {0} failed: {1}", item.view.ID, err)
	} else {
		item.view.State = "closed"
	}
	m.active--
	// Retain the terminal result long enough to resolve an interrupted create.
	time.AfterFunc(2*time.Minute, func() {
		m.mu.Lock()
		delete(m.entries, item.view.ID)
		delete(m.byRequest, item.request)
		m.mu.Unlock()
	})
}

func (m *Manager) Reservation(id string) (Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.entries[id]
	if item == nil {
		return Reservation{}, ErrNotFound
	}
	return item.view, nil
}

func (m *Manager) Close(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if item := m.entries[id]; item != nil && item.view.State != "closed" && item.view.State != "failed" {
		m.close(item)
	}
}

func (m *Manager) close(item *entry) {
	item.view.State = "closing"
	item.view.Room = nil
	item.cancel()
}

func (m *Manager) Activate(id, creator string) (Reservation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item := m.entries[id]
	if item == nil {
		return Reservation{}, ErrNotFound
	}
	if item.creator != creator || (item.view.State != "ready" && item.view.State != "active") {
		return Reservation{}, ErrConflict
	}
	item.expiry.Stop()
	item.view.State = "active"
	return item.view, nil
}

func (m *Manager) Stop() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.running.Wait()
}
