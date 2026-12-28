package audible

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	requestTimeout   = 20 * time.Second
	maxResponseBytes = 4 << 20
	lastPositionsN   = 25
	tokenSkew        = 60 * time.Second
)

// Endpoints overrides Amazon/Audible base URLs in tests. Empty fields use the
// marketplace defaults.
type Endpoints struct {
	AmazonAPI  string // e.g. https://api.amazon.com or a mock
	AudibleAPI string // e.g. https://api.audible.com or a mock
}

type apiClient struct {
	http      *http.Client
	endpoints Endpoints
	nowMu     sync.RWMutex
	now       func() time.Time
}

func (c *apiClient) amazonBase(m Marketplace) string {
	if c.endpoints.AmazonAPI != "" {
		return strings.TrimRight(c.endpoints.AmazonAPI, "/")
	}
	return "https://api.amazon." + m.Domain
}

func (c *apiClient) audibleBase(m Marketplace) string {
	if c.endpoints.AudibleAPI != "" {
		return strings.TrimRight(c.endpoints.AudibleAPI, "/")
	}
	return "https://api.audible." + m.Domain
}

func (c *apiClient) clock() time.Time {
	c.nowMu.RLock()
	now := c.now
	c.nowMu.RUnlock()
	if now != nil {
		return now()
	}
	return time.Now()
}

func (c *apiClient) setNow(now func() time.Time) {
	c.nowMu.Lock()
	c.now = now
	c.nowMu.Unlock()
}

type registerResponse struct {
	Response struct {
		Success struct {
			Tokens struct {
				Bearer struct {
					AccessToken  string `json:"access_token"`
					RefreshToken string `json:"refresh_token"`
					ExpiresIn    any    `json:"expires_in"`
				} `json:"bearer"`
				MacDMS struct {
					ADPToken         string `json:"adp_token"`
					DevicePrivateKey string `json:"device_private_key"`
				} `json:"mac_dms"`
			} `json:"tokens"`
		} `json:"success"`
	} `json:"response"`
}

func (c *apiClient) register(ctx context.Context, m Marketplace, code, verifier, serial string) (credentials, error) {
	body := map[string]any{
		"requested_token_type": []string{"bearer", "mac_dms", "website_cookies", "store_authentication_cookie"},
		"cookies":              map[string]any{"website_cookies": []any{}, "domain": ".amazon." + m.Domain},
		"registration_data": map[string]string{
			"domain":           "Device",
			"app_version":      appVersion,
			"device_serial":    serial,
			"device_type":      deviceType,
			"device_name":      "%FIRST_NAME%%FIRST_NAME_POSSESSIVE_STRING%%DUPE_STRATEGY_1ST%Monstrobook",
			"os_version":       osVersion,
			"software_version": softwareVer,
			"device_model":     deviceModel,
			"app_name":         appName,
		},
		"auth_data": map[string]string{
			"client_id":          clientID(serial),
			"authorization_code": code,
			"code_verifier":      verifier,
			"code_algorithm":     "SHA-256",
			"client_domain":      "DeviceLegacy",
		},
		"requested_extensions": []string{"device_info", "customer_info"},
	}
	var resp registerResponse
	if err := c.doJSON(ctx, http.MethodPost, c.amazonBase(m)+"/auth/register", nil, body, &resp); err != nil {
		return credentials{}, fmt.Errorf("register Audible device: %w", err)
	}
	expires, err := parseExpiresIn(resp.Response.Success.Tokens.Bearer.ExpiresIn)
	if err != nil {
		return credentials{}, err
	}
	cred := credentials{
		AccessToken:      resp.Response.Success.Tokens.Bearer.AccessToken,
		RefreshToken:     resp.Response.Success.Tokens.Bearer.RefreshToken,
		ExpiresAt:        c.clock().Add(time.Duration(expires) * time.Second).UnixMilli(),
		ADPToken:         resp.Response.Success.Tokens.MacDMS.ADPToken,
		DevicePrivateKey: resp.Response.Success.Tokens.MacDMS.DevicePrivateKey,
		DeviceSerial:     serial,
	}
	if cred.AccessToken == "" || cred.RefreshToken == "" || cred.ADPToken == "" || cred.DevicePrivateKey == "" {
		return credentials{}, fmt.Errorf("register Audible device: incomplete token response")
	}
	return cred, nil
}

func parseExpiresIn(v any) (int64, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case string:
		parsed, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("expires_in: %w", err)
		}
		return parsed, nil
	case json.Number:
		return n.Int64()
	case nil:
		return 3600, nil
	default:
		return 0, fmt.Errorf("expires_in has unexpected type")
	}
}

func (c *apiClient) refresh(ctx context.Context, m Marketplace, cred credentials) (credentials, error) {
	form := url.Values{
		"app_name":             {appName},
		"app_version":          {appVersion},
		"source_token":         {cred.RefreshToken},
		"requested_token_type": {"access_token"},
		"source_token_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.amazonBase(m)+"/auth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return cred, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var resp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"`
	}
	if err := c.do(req, &resp); err != nil {
		return cred, fmt.Errorf("refresh Audible token: %w", err)
	}
	if resp.AccessToken == "" {
		return cred, fmt.Errorf("refresh Audible token: empty access token")
	}
	expires, err := parseExpiresIn(resp.ExpiresIn)
	if err != nil {
		return cred, err
	}
	cred.AccessToken = resp.AccessToken
	cred.ExpiresAt = c.clock().Add(time.Duration(expires) * time.Second).UnixMilli()
	return cred, nil
}

func (c *apiClient) deregister(ctx context.Context, m Marketplace, accessToken string) error {
	headers := http.Header{"Authorization": {"Bearer " + accessToken}}
	return c.doJSON(ctx, http.MethodPost, c.amazonBase(m)+"/auth/deregister", headers, map[string]bool{"deregister_all_existing_accounts": false}, nil)
}

// Position is one Audible last-heard annotation.
type Position struct {
	ASIN        string
	PositionMs  int64
	LastUpdated int64
	Status      string
	ACR         string
}

type lastPositionsResponse struct {
	Annots []struct {
		ASIN string `json:"asin"`
		ACR  string `json:"acr"`
		Last struct {
			Status      string          `json:"status"`
			PositionMs  json.RawMessage `json:"position_ms"`
			LastUpdated json.RawMessage `json:"last_updated"`
		} `json:"last_position_heard"`
	} `json:"asin_last_position_heard_annots"`
}

func (c *apiClient) lastPositions(ctx context.Context, m Marketplace, cred credentials, asins []string) (map[string]Position, credentials, error) {
	out := make(map[string]Position, len(asins))
	var err error
	for start := 0; start < len(asins); start += lastPositionsN {
		end := min(start+lastPositionsN, len(asins))
		cred, err = c.lastPositionsChunk(ctx, m, cred, asins[start:end], out)
		if err != nil {
			return out, cred, err
		}
	}
	return out, cred, nil
}

func (c *apiClient) lastPositionsChunk(ctx context.Context, m Marketplace, cred credentials, asins []string, out map[string]Position) (credentials, error) {
	if len(asins) == 0 {
		return cred, nil
	}
	path := "/1.0/annotations/lastpositions?" + url.Values{"asins": {strings.Join(asins, ",")}}.Encode()
	var resp lastPositionsResponse
	cred, err := c.signedJSON(ctx, m, cred, http.MethodGet, path, nil, &resp)
	if err != nil && len(asins) > 1 && overflowStatus(err) {
		mid := len(asins) / 2
		cred, err = c.lastPositionsChunk(ctx, m, cred, asins[:mid], out)
		if err != nil {
			return cred, err
		}
		return c.lastPositionsChunk(ctx, m, cred, asins[mid:], out)
	}
	if err != nil {
		return cred, err
	}
	for _, a := range resp.Annots {
		pos := Position{
			ASIN:        strings.ToUpper(a.ASIN),
			PositionMs:  parseMillisValue(a.Last.PositionMs),
			LastUpdated: parseLastUpdated(a.Last.LastUpdated),
			Status:      a.Last.Status,
			ACR:         a.ACR,
		}
		out[pos.ASIN] = pos
	}
	return cred, nil
}

func overflowStatus(err error) bool {
	status, ok := statusCode(err)
	return ok && (status == http.StatusBadRequest || status == http.StatusRequestURITooLong)
}

const libraryPageSize = 50

type libraryListResponse struct {
	Items []struct {
		ASIN string `json:"asin"`
	} `json:"items"`
	TotalResults int `json:"total_results"`
}

type libraryItemResponse struct {
	Item struct {
		ASIN string `json:"asin"`
	} `json:"item"`
}

// libraryASINs pages GET /1.0/library from page 1. Audible rejects page=0.
func (c *apiClient) libraryASINs(ctx context.Context, m Marketplace, cred credentials) (map[string]bool, credentials, error) {
	owned := map[string]bool{}
	for page := 1; ; page++ {
		path := "/1.0/library?" + url.Values{
			"num_results":     {strconv.Itoa(libraryPageSize)},
			"page":            {strconv.Itoa(page)},
			"response_groups": {"product_attrs"},
		}.Encode()
		var resp libraryListResponse
		var err error
		cred, err = c.signedJSON(ctx, m, cred, http.MethodGet, path, nil, &resp)
		if err != nil {
			return owned, cred, err
		}
		for _, item := range resp.Items {
			asin := strings.ToUpper(strings.TrimSpace(item.ASIN))
			if asin != "" {
				owned[asin] = true
			}
		}
		if len(resp.Items) == 0 || (resp.TotalResults > 0 && len(owned) >= resp.TotalResults) || len(resp.Items) < libraryPageSize {
			return owned, cred, nil
		}
	}
}

func (c *apiClient) libraryOwns(ctx context.Context, m Marketplace, cred credentials, asin string) (bool, credentials, error) {
	path := "/1.0/library/" + url.PathEscape(asin) + "?" + url.Values{"response_groups": {"product_attrs"}}.Encode()
	var resp libraryItemResponse
	cred, err := c.signedJSON(ctx, m, cred, http.MethodGet, path, nil, &resp)
	if err != nil {
		if status, ok := statusCode(err); ok && status == http.StatusNotFound {
			return false, cred, nil
		}
		return false, cred, err
	}
	return strings.EqualFold(strings.TrimSpace(resp.Item.ASIN), asin), cred, nil
}

func (c *apiClient) putPosition(ctx context.Context, m Marketplace, cred credentials, asin, acr string, positionMs int64) (credentials, error) {
	body := map[string]any{"asin": asin, "position_ms": positionMs, "acr": acr}
	return c.signedJSON(ctx, m, cred, http.MethodPut, "/1.0/lastpositions/"+url.PathEscape(asin), body, nil)
}

type contentMetadataResponse struct {
	ContentMetadata struct {
		ContentReference struct {
			ACR string `json:"acr"`
		} `json:"content_reference"`
	} `json:"content_metadata"`
}

// contentACR reads the Audible Content Reference required by PUT lastpositions.
// Live lastpositions and library responses omit acr; this metadata call returns
// content_metadata.content_reference.acr for a title the account can access.
func (c *apiClient) contentACR(ctx context.Context, m Marketplace, cred credentials, asin string) (string, credentials, error) {
	path := "/1.0/content/" + url.PathEscape(asin) + "/metadata?" + url.Values{
		"response_groups": {"content_reference"},
		"drm_type":        {"Adrm"},
		"quality":         {"High"},
	}.Encode()
	var resp contentMetadataResponse
	cred, err := c.signedJSON(ctx, m, cred, http.MethodGet, path, nil, &resp)
	if err != nil {
		return "", cred, err
	}
	return resp.ContentMetadata.ContentReference.ACR, cred, nil
}

func (c *apiClient) signedJSON(ctx context.Context, m Marketplace, cred credentials, method, path string, body any, dest any) (credentials, error) {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return cred, err
		}
	}
	do := func(cred credentials) error {
		key, err := parsePrivateKey(cred.DevicePrivateKey)
		if err != nil {
			return err
		}
		headers, err := signRequest(method, path, payload, cred.ADPToken, key, c.clock())
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.audibleBase(m)+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return c.do(req, dest)
	}
	var err error
	cred, err = c.ensureFresh(ctx, m, cred)
	if err != nil {
		return cred, err
	}
	err = do(cred)
	if isUnauthorized(err) {
		cred, err = c.refresh(ctx, m, cred)
		if err != nil {
			return cred, err
		}
		err = do(cred)
	}
	return cred, err
}

func (c *apiClient) ensureFresh(ctx context.Context, m Marketplace, cred credentials) (credentials, error) {
	if cred.ExpiresAt == 0 || c.clock().Add(tokenSkew).UnixMilli() < cred.ExpiresAt {
		return cred, nil
	}
	return c.refresh(ctx, m, cred)
}

func (c *apiClient) doJSON(ctx context.Context, method, endpoint string, headers http.Header, body any, dest any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, vs := range headers {
		req.Header[k] = vs
	}
	return c.do(req, dest)
}

type statusError struct {
	Status int
}

func (e *statusError) Error() string { return fmt.Sprintf("Audible HTTP %d", e.Status) }

func statusCode(err error) (int, bool) {
	var se *statusError
	if !errors.As(err, &se) {
		return 0, false
	}
	return se.Status, true
}

func isUnauthorized(err error) bool {
	status, ok := statusCode(err)
	return ok && (status == http.StatusUnauthorized || status == http.StatusForbidden)
}

func (c *apiClient) do(req *http.Request, dest any) error {
	ctx, cancel := context.WithTimeout(req.Context(), requestTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("Audible response exceeded %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &statusError{Status: resp.StatusCode}
	}
	if dest == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("decode Audible response: %w", err)
	}
	return nil
}

func parseMillisValue(raw json.RawMessage) int64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return 0
		}
		return parseMillisString(s)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return 0
	}
	if i, err := n.Int64(); err == nil {
		return i
	}
	f, err := n.Float64()
	if err != nil {
		return 0
	}
	return int64(f)
}

func parseLastUpdated(raw json.RawMessage) int64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0
	}
	if raw[0] != '"' {
		return parseMillisValue(raw)
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return 0
	}
	return parseMillisString(s)
}

func parseMillisString(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return normalizeEpoch(n)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return normalizeEpoch(int64(f))
	}
	layouts := []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		time.RFC3339Nano,
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMilli()
		}
	}
	return 0
}

func normalizeEpoch(n int64) int64 {
	if n > 0 && n < 1e12 {
		return n * 1000
	}
	return n
}
