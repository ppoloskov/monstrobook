package audible

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"monstrobook/internal/auth"
	"monstrobook/internal/httpx"
	"monstrobook/internal/ids"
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
	mux.Handle("PATCH /api/me/audible/accounts/{accountId}", api(h.updateAccount))
	mux.Handle("POST /api/me/audible/sync", api(h.syncNow))
	mux.Handle("DELETE /api/me/audible/accounts/{accountId}", api(h.disconnectAccount))
	mux.Handle("DELETE /api/me/audible", api(h.disconnect))
}

// AccountStatus is one linked Audible account without secrets.
type AccountStatus struct {
	ID          string      `json:"id"`
	Label       string      `json:"label"`
	Marketplace string      `json:"marketplace"`
	Enabled     bool        `json:"enabled"`
	LastSyncAt  *int64      `json:"lastSyncAt"`
	LastResult  *SyncResult `json:"lastResult,omitempty"`
}

// Status is the client-visible Audible link state. It never includes tokens.
type Status struct {
	Connected          bool            `json:"connected"`
	Enabled            bool            `json:"enabled"`
	IntervalMinutes    int             `json:"intervalMinutes"`
	PullTimeoutSeconds int             `json:"pullTimeoutSeconds"`
	LastSyncAt         *int64          `json:"lastSyncAt"`
	LastResult         *SyncResult     `json:"lastResult,omitempty"`
	Accounts           []AccountStatus `json:"accounts"`
	Marketplaces       []Marketplace   `json:"marketplaces"`
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) readStatus(r *http.Request, userID string) (Status, error) {
	st := Status{
		Marketplaces: Marketplaces(), IntervalMinutes: defaultInterval,
		PullTimeoutSeconds: defaultPullTimeout, Accounts: []AccountStatus{},
	}
	settings, err := h.store.loadSettings(r.Context(), userID)
	if err != nil {
		return Status{}, httpx.Internal("Unable to read Audible settings", err)
	}
	accounts, err := h.store.listAccounts(r.Context(), userID)
	if err != nil {
		return Status{}, httpx.Internal("Unable to read Audible settings", err)
	}
	st.Enabled = settings.Enabled
	st.IntervalMinutes = settings.IntervalMinutes
	st.PullTimeoutSeconds = settings.PullTimeoutSeconds
	if st.PullTimeoutSeconds <= 0 {
		st.PullTimeoutSeconds = defaultPullTimeout
	}
	if settings.LastSyncAt != 0 {
		st.LastSyncAt = &settings.LastSyncAt
	}
	if settings.LastResult.At != 0 || settings.LastResult.Error != "" {
		result := settings.LastResult
		st.LastResult = &result
	}
	for _, acc := range accounts {
		item := AccountStatus{ID: acc.ID, Label: acc.Label, Marketplace: acc.Marketplace, Enabled: acc.Enabled}
		if acc.LastSyncAt != 0 {
			item.LastSyncAt = &acc.LastSyncAt
		}
		if acc.LastResult.At != 0 || acc.LastResult.Error != "" {
			result := acc.LastResult
			item.LastResult = &result
		}
		st.Accounts = append(st.Accounts, item)
	}
	st.Connected = len(st.Accounts) > 0
	return st, nil
}

type connectRequest struct {
	Marketplace string `json:"marketplace"`
	Label       string `json:"label"`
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
	pending := pendingLogin{Marketplace: market.Code, Label: defaultLabel(market.Code, req.Label), Serial: serial, Verifier: verifier}
	if err := h.store.putPending(r.Context(), user.ID, pending, expires); err != nil {
		return httpx.Internal("Unable to start Audible login", err)
	}
	return httpx.JSON(w, r, connectResponse{LoginURL: oauthURL(market, serial, verifier), ExpiresAt: expires})
}

type completeRequest struct {
	RedirectURL string `json:"redirectUrl"`
	Label       string `json:"label"`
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
	label := pending.Label
	if strings.TrimSpace(req.Label) != "" {
		label = defaultLabel(market.Code, req.Label)
	}
	id, err := ids.New()
	if err != nil {
		return httpx.Internal("Unable to save Audible credentials", err)
	}
	existing, err := h.store.listAccounts(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to save Audible credentials", err)
	}
	settings, err := h.store.loadSettings(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to save Audible credentials", err)
	}
	if len(existing) == 0 {
		settings.Enabled = true
		settings.IntervalMinutes = defaultInterval
		settings.PullTimeoutSeconds = defaultPullTimeout
		if err := h.store.saveSettings(r.Context(), settings); err != nil {
			return httpx.Internal("Unable to save Audible credentials", err)
		}
	}
	acc := Account{ID: id, UserID: user.ID, Label: label, Marketplace: market.Code, Enabled: true, Credentials: cred}
	if err := h.store.saveAccount(r.Context(), acc); err != nil {
		return httpx.Internal("Unable to save Audible credentials", err)
	}
	if settings.Enabled {
		h.startAccountSync(user, acc.ID)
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
	accounts, err := h.store.listAccounts(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	if len(accounts) == 0 {
		return httpx.BadRequest("Audible is not connected")
	}
	settings, err := h.store.loadSettings(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	if req.Enabled != nil {
		settings.Enabled = *req.Enabled
	}
	if req.IntervalMinutes != nil {
		minutes, err := clampInterval(*req.IntervalMinutes)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		settings.IntervalMinutes = minutes
	}
	if req.PullTimeoutSeconds != nil {
		seconds, err := clampPullTimeout(*req.PullTimeoutSeconds)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		settings.PullTimeoutSeconds = seconds
	}
	if err := h.store.saveSettings(r.Context(), settings); err != nil {
		return httpx.Internal("Unable to save Audible settings", err)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

type accountUpdateRequest struct {
	Label   *string `json:"label"`
	Enabled *bool   `json:"enabled"`
}

func (h *Handler) updateAccount(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	req, err := httpx.Decode[accountUpdateRequest](w, r)
	if err != nil {
		return err
	}
	acc, ok, err := h.store.loadAccount(r.Context(), user.ID, r.PathValue("accountId"))
	if err != nil {
		return httpx.Internal("Unable to read Audible account", err)
	}
	if !ok {
		return httpx.NotFound()
	}
	if req.Label != nil {
		acc.Label = defaultLabel(acc.Marketplace, *req.Label)
	}
	if req.Enabled != nil {
		acc.Enabled = *req.Enabled
	}
	if err := h.store.saveAccount(r.Context(), acc); err != nil {
		return httpx.Internal("Unable to save Audible account", err)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) startAccountSync(user *auth.Principal, accountID string) {
	h.async.Add(1)
	go func() {
		defer h.async.Done()
		ctx, cancel := context.WithTimeout(h.ctx, 2*time.Minute)
		defer cancel()
		if _, err := h.syncLocked(ctx, user, accountID); err != nil && ctx.Err() == nil {
			slog.Info("audible initial sync skipped", "user", user.ID, "error", err)
		}
	}()
}

type syncRequest struct {
	AccountID string `json:"accountId"`
}

func (h *Handler) syncNow(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	accounts, err := h.store.listAccounts(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	if len(accounts) == 0 {
		return httpx.BadRequest("Audible is not connected")
	}
	req, err := decodeOptional[syncRequest](w, r)
	if err != nil {
		return err
	}
	result, err := h.syncLocked(r.Context(), user, strings.TrimSpace(req.AccountID))
	if err != nil {
		if strings.Contains(err.Error(), "already running") {
			return httpx.Error(http.StatusConflict, "Audible sync already running")
		}
		if strings.Contains(err.Error(), "not found") {
			return httpx.NotFound()
		}
		return httpx.Internal("Audible sync failed", err)
	}
	return httpx.JSON(w, r, result)
}

func decodeOptional[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var zero T
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, httpx.DefaultBodyLimit))
	if err != nil {
		return zero, httpx.BadRequest("Invalid request body")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return zero, nil
	}
	if err := json.Unmarshal(data, &zero); err != nil {
		return zero, httpx.BadRequest("Invalid request body")
	}
	return zero, nil
}

func (h *Handler) disconnectAccount(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	acc, ok, err := h.store.loadAccount(r.Context(), user.ID, r.PathValue("accountId"))
	if err != nil {
		return httpx.Internal("Unable to read Audible account", err)
	}
	if !ok {
		return httpx.NotFound()
	}
	h.deregisterAccount(r, acc)
	if err := h.store.deleteAccount(r.Context(), user.ID, acc.ID); err != nil {
		return httpx.Internal("Unable to disconnect Audible", err)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) disconnect(w http.ResponseWriter, r *http.Request, user *auth.Principal) error {
	accounts, err := h.store.listAccounts(r.Context(), user.ID)
	if err != nil {
		return httpx.Internal("Unable to read Audible settings", err)
	}
	for _, acc := range accounts {
		h.deregisterAccount(r, acc)
	}
	if err := h.store.deleteUser(r.Context(), user.ID); err != nil {
		return httpx.Internal("Unable to disconnect Audible", err)
	}
	st, err := h.readStatus(r, user.ID)
	if err != nil {
		return err
	}
	return httpx.JSON(w, r, st)
}

func (h *Handler) deregisterAccount(r *http.Request, acc Account) {
	market, err := lookupMarketplace(acc.Marketplace)
	if err != nil {
		return
	}
	cred, refreshErr := h.client.ensureFresh(r.Context(), market, acc.Credentials)
	if refreshErr == nil {
		_ = h.client.deregister(r.Context(), market, cred.AccessToken)
	}
}
