package audible

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/httpx"
)

type userHandler func(w http.ResponseWriter, r *http.Request, user *auth.Principal) error

func api(next userHandler) httpx.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		user := auth.User(r.Context())
		if user == nil {
			return httpx.Error(http.StatusUnauthorized, "Unauthorized")
		}
		return next(w, r, user)
	}
}

// Routes registers the Audible API and the standalone settings page.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /audible", httpx.Handler(h.page))
	mux.Handle("GET /api/me/audible", api(h.status))
	mux.Handle("POST /api/me/audible/connect", api(h.connect))
	mux.Handle("POST /api/me/audible/complete", api(h.complete))
	mux.Handle("PATCH /api/me/audible", api(h.update))
	mux.Handle("POST /api/me/audible/sync", api(h.syncNow))
	mux.Handle("DELETE /api/me/audible", api(h.disconnect))
}

// Status is the client-visible Audible link state. It never includes tokens.
type Status struct {
	Connected          bool          `json:"connected"`
	Marketplace        string        `json:"marketplace,omitempty"`
	Enabled            bool          `json:"enabled"`
	IntervalMinutes    int           `json:"intervalMinutes"`
	PullTimeoutSeconds int           `json:"pullTimeoutSeconds"`
	LastSyncAt         *int64        `json:"lastSyncAt"`
	LastResult         *SyncResult   `json:"lastResult,omitempty"`
	Marketplaces       []Marketplace `json:"marketplaces"`
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) readStatus(r *http.Request, userID string) (Status, error) {
	st := Status{Marketplaces: Marketplaces(), IntervalMinutes: defaultInterval, PullTimeoutSeconds: defaultPullTimeout}
	acc, ok, err := h.store.loadAccount(r.Context(), userID)
	if err != nil {
		return Status{}, httpx.Internal("Unable to read Audible settings", err)
	}
	if ok {
		st.Connected = true
		st.Marketplace = acc.Marketplace
		st.Enabled = acc.Enabled
		st.IntervalMinutes = acc.IntervalMinutes
		st.PullTimeoutSeconds = acc.PullTimeoutSeconds
		if st.PullTimeoutSeconds <= 0 {
			st.PullTimeoutSeconds = defaultPullTimeout
		}
		if acc.LastSyncAt != 0 {
			st.LastSyncAt = &acc.LastSyncAt
		}
		if acc.LastResult.At != 0 || acc.LastResult.Error != "" {
			result := acc.LastResult
			st.LastResult = &result
		}
	}
	return st, nil
}

type connectRequest struct {
	Marketplace string `json:"marketplace"`
}

type connectResponse struct {
	LoginURL  string `json:"loginUrl"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (h *Handler) connect(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	req, err := httpx.Decode[connectRequest](w, r)
	if err != nil {
		return err
	}
	market, err := lookupMarketplace(req.Marketplace)
	if err != nil {
		return httpx.BadRequest("Unsupported Audible marketplace")
	}
	serial, err := randomSerial()
	if err != nil {
		return httpx.Internal("Unable to start Audible login", err)
	}
	verifier, err := newVerifier()
	if err != nil {
		return httpx.Internal("Unable to start Audible login", err)
	}
	expires := h.client.clock().UnixMilli() + pendingTTL
	if err := h.store.putPending(r.Context(), user.ID, pendingLogin{Marketplace: market.Code, Serial: serial, Verifier: verifier}, expires); err != nil {
		return httpx.Internal("Unable to start Audible login", err)
	}
	return httpx.JSON(w, r, connectResponse{LoginURL: oauthURL(market, serial, verifier), ExpiresAt: expires})
}

type completeRequest struct {
	RedirectURL string `json:"redirectUrl"`
}

func (h *Handler) complete(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	req, err := httpx.Decode[completeRequest](w, r)
	if err != nil {
		return err
	}
	code, err := authorizationCode(req.RedirectURL)
	if err != nil {
		return httpx.BadRequest("Redirect URL is missing the Amazon authorization code")
	}
	pending, err := h.store.takePending(r.Context(), user.ID, h.client.clock().UnixMilli())
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	market, err := lookupMarketplace(pending.Marketplace)
	if err != nil {
		return httpx.BadRequest("Unsupported Audible marketplace")
	}
	cred, err := h.client.register(r.Context(), market, code, pending.Verifier, pending.Serial)
	if err != nil {
		return httpx.Internal("Unable to register the Audible device", err)
	}
	acc := Account{
		UserID: user.ID, Marketplace: market.Code, Enabled: true,
		IntervalMinutes: defaultInterval, PullTimeoutSeconds: defaultPullTimeout, Credentials: cred,
	}
	firstConnect := true
	if existing, ok, loadErr := h.store.loadAccount(r.Context(), user.ID); loadErr != nil {
		return httpx.Internal("Unable to save Audible credentials", loadErr)
	} else if ok {
		firstConnect = false
		acc.Enabled = existing.Enabled
		acc.IntervalMinutes = existing.IntervalMinutes
		acc.PullTimeoutSeconds = existing.PullTimeoutSeconds
		acc.LastSyncAt = existing.LastSyncAt
		acc.LastResult = existing.LastResult
	}
	if err := h.store.saveAccount(r.Context(), acc); err != nil {
		return httpx.Internal("Unable to save Audible credentials", err)
	}
	if firstConnect && acc.Enabled {
		h.startInitialSync(user)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

type updateRequest struct {
	Enabled            *bool `json:"enabled"`
	IntervalMinutes    *int  `json:"intervalMinutes"`
	PullTimeoutSeconds *int  `json:"pullTimeoutSeconds"`
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	req, err := httpx.Decode[updateRequest](w, r)
	if err != nil {
		return err
	}
	acc, ok, err := h.store.loadAccount(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	if !ok {
		return httpx.BadRequest("Audible is not connected")
	}
	if req.Enabled != nil {
		acc.Enabled = *req.Enabled
	}
	if req.IntervalMinutes != nil {
		minutes, err := clampInterval(*req.IntervalMinutes)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		acc.IntervalMinutes = minutes
	}
	if req.PullTimeoutSeconds != nil {
		seconds, err := clampPullTimeout(*req.PullTimeoutSeconds)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		acc.PullTimeoutSeconds = seconds
	}
	if err := h.store.saveAccount(r.Context(), acc); err != nil {
		return httpx.Internal("Unable to save Audible settings", err)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) startInitialSync(user *auth.Principal) {
	h.async.Add(1)
	go func() {
		defer h.async.Done()
		ctx, cancel := context.WithTimeout(h.ctx, 2*time.Minute)
		defer cancel()
		if _, err := h.syncLocked(ctx, user); err != nil && ctx.Err() == nil {
			slog.Info("audible initial sync skipped", "user", user.ID, "error", err)
		}
	}()
}

func (h *Handler) syncNow(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	if _, ok, err := h.store.loadAccount(r.Context(), user.ID); err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	} else if !ok {
		return httpx.BadRequest("Audible is not connected")
	}
	result, err := h.syncLocked(r.Context(), user)
	if err != nil {
		if strings.Contains(err.Error(), "already running") {
			return httpx.Error(http.StatusConflict, "Audible sync already running")
		}
		return httpx.Internal("Audible sync failed", err)
	}
	return httpx.JSON(w, r, result)
}

func (h *Handler) disconnect(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	acc, ok, err := h.store.loadAccount(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	if ok {
		if market, mErr := lookupMarketplace(acc.Marketplace); mErr == nil {
			cred, refreshErr := h.client.ensureFresh(r.Context(), market, acc.Credentials)
			if refreshErr == nil {
				_ = h.client.deregister(r.Context(), market, cred.AccessToken)
			}
		}
	}
	if err := h.store.deleteAccount(r.Context(), user.ID); err != nil {
		return httpx.Internal("Unable to disconnect Audible", err)
	}
	return httpx.JSON(w, r, Status{Marketplaces: Marketplaces(), IntervalMinutes: defaultInterval, PullTimeoutSeconds: defaultPullTimeout})
}
