// Package audible links a Monstrobook user to an Audible marketplace and
// synchronises listening progress in both directions. Credentials live in a
// sidecar SQLite file under the config directory so the Audiobookshelf schema
// stays unchanged.
package audible

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/db"
	"monstrobook/internal/events"
	"monstrobook/internal/httpx"
	"monstrobook/internal/playback"
)

const (
	defaultInterval = 0
	minInterval     = 5
	maxInterval     = 7 * 24 * 60
	scheduleEvery   = 30 * time.Second
)

// Handler owns Audible connect, settings, sync and the background scheduler.
type Handler struct {
	db       *db.DB
	auth     *auth.Service
	progress *playback.Progress
	emit     events.Emitter
	store    *store
	client   *apiClient
	basePath string

	mu      sync.Mutex
	syncing map[string]bool
	items   map[itemKey]itemState
	unowned map[ownKey]time.Time
	userMu  map[string]*sync.Mutex
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	async   sync.WaitGroup
}

// Options configures Handler construction.
type Options struct {
	ConfigDir string
	Secret    []byte
	BasePath  string
	Client    *http.Client
	Endpoints Endpoints
	Now       func() time.Time
}

// New opens the sidecar credential store and returns a Handler. Secret is the
// server token secret used to encrypt credentials at rest.
func New(d *db.DB, authn *auth.Service, progress *playback.Progress, emit events.Emitter, opt Options) (*Handler, error) {
	if len(opt.Secret) == 0 {
		return nil, fmt.Errorf("audible: encryption secret is empty")
	}
	if opt.ConfigDir == "" {
		return nil, fmt.Errorf("audible: config directory is empty")
	}
	st, err := openStore(filepath.Join(opt.ConfigDir, "audible.sqlite"), opt.Secret)
	if err != nil {
		return nil, err
	}
	client := opt.Client
	if client == nil {
		client = httpx.NewSafeClient()
	}
	ctx, stop := context.WithCancel(context.Background())
	h := &Handler{
		db: d, auth: authn, progress: progress, emit: emit, store: st,
		client:   &apiClient{http: client, endpoints: opt.Endpoints, now: opt.Now},
		basePath: opt.BasePath, syncing: map[string]bool{}, items: map[itemKey]itemState{},
		unowned: map[ownKey]time.Time{}, userMu: map[string]*sync.Mutex{}, ctx: ctx, stop: stop,
	}
	h.wg.Add(1)
	go h.schedule()
	return h, nil
}

// Close stops the scheduler and closes the sidecar store.
func (h *Handler) Close() {
	if h == nil {
		return
	}
	h.stop()
	h.wg.Wait()
	h.async.Wait()
	if err := h.store.Close(); err != nil {
		slog.Error("close audible store", "error", err)
	}
}

func (h *Handler) schedule() {
	defer h.wg.Done()
	ticker := time.NewTicker(scheduleEvery)
	defer ticker.Stop()
	h.runDue()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-ticker.C:
			h.runDue()
		}
	}
}

func (h *Handler) runDue() {
	users, err := h.store.listDueUsers(h.ctx)
	if err != nil {
		if h.ctx.Err() == nil {
			slog.Error("list audible accounts", "error", err)
		}
		return
	}
	now := h.clock()
	for _, st := range users {
		if !due(st, now) {
			continue
		}
		user, err := h.principal(h.ctx, st.UserID)
		if err != nil {
			slog.Error("audible scheduled sync user", "user", st.UserID, "error", err)
			continue
		}
		if _, err := h.syncLocked(h.ctx, user, ""); err != nil {
			slog.Error("audible scheduled sync", "user", st.UserID, "error", err)
		}
	}
}

func (h *Handler) principal(ctx context.Context, userID string) (*auth.Principal, error) {
	var row db.User
	if err := h.db.Get(ctx, &row, `SELECT * FROM users WHERE id = ?`, userID); err != nil {
		return nil, err
	}
	if !row.IsActive {
		return nil, fmt.Errorf("user is inactive")
	}
	return auth.NewPrincipal(row), nil
}

func (h *Handler) syncLocked(ctx context.Context, user *auth.Principal, accountID string) (SyncResult, error) {
	h.mu.Lock()
	if h.syncing[user.ID] {
		h.mu.Unlock()
		return SyncResult{}, fmt.Errorf("Audible sync already running")
	}
	h.syncing[user.ID] = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.syncing, user.ID)
		h.mu.Unlock()
	}()
	lock := h.userLock(user.ID)
	lock.Lock()
	defer lock.Unlock()
	return h.syncUser(ctx, user, accountID)
}

func (h *Handler) notify(ctx context.Context, user *auth.Principal) {
	if h.auth == nil || h.emit == nil {
		return
	}
	view, err := h.auth.ViewWithProgress(ctx, user.User)
	if err != nil {
		slog.Error("audible user view", "user", user.ID, "error", err)
		return
	}
	h.emit.ToUser(user.ID, "user_updated", view)
}

func pullTimeoutOf(st userSettings) time.Duration {
	sec := st.PullTimeoutSeconds
	if sec <= 0 {
		sec = defaultPullTimeout
	}
	return time.Duration(sec) * time.Second
}

func clampPullTimeout(seconds int) (int, error) {
	if seconds < minPullTimeout || seconds > maxPullTimeout {
		return 0, fmt.Errorf("pullTimeoutSeconds must be between %d and %d", minPullTimeout, maxPullTimeout)
	}
	return seconds, nil
}

func clampInterval(minutes int) (int, error) {
	if minutes == 0 {
		return 0, nil
	}
	if minutes < minInterval || minutes > maxInterval {
		return 0, fmt.Errorf("intervalMinutes must be 0 (off) or between %d and %d", minInterval, maxInterval)
	}
	return minutes, nil
}
