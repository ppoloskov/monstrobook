package audible

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
)

const (
	deviceType     = "A2CZJZGLK2JJVM"
	appName        = "Audible"
	appVersion     = "4.60"
	osVersion      = "26.2"
	softwareVer    = "46000856"
	deviceModel    = "iPhone"
	pendingTTL     = 10 * 60 * 1000 // milliseconds
	serialAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

func randomSerial() (string, error) {
	raw := make([]byte, 40)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("device serial: %w", err)
	}
	out := make([]byte, 40)
	for i, b := range raw {
		out[i] = serialAlphabet[int(b)%len(serialAlphabet)]
	}
	return string(out), nil
}

func clientID(serial string) string {
	return hex.EncodeToString([]byte(serial + "#" + deviceType))
}

func newVerifier() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("pkce verifier: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func challengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func oauthURL(m Marketplace, serial, verifier string) string {
	q := url.Values{
		"openid.oa2.response_type":         {"code"},
		"openid.oa2.code_challenge_method": {"S256"},
		"openid.oa2.code_challenge":        {challengeS256(verifier)},
		"openid.return_to":                 {"https://www.amazon." + m.Domain + "/ap/maplanding"},
		"openid.assoc_handle":              {"amzn_audible_ios_" + m.Code},
		"openid.identity":                  {"http://specs.openid.net/auth/2.0/identifier_select"},
		"pageId":                           {"amzn_audible_ios"},
		"accountStatusPolicy":              {"P1"},
		"openid.claimed_id":                {"http://specs.openid.net/auth/2.0/identifier_select"},
		"openid.mode":                      {"checkid_setup"},
		"openid.ns.oa2":                    {"http://www.amazon.com/ap/ext/oauth/2"},
		"openid.oa2.client_id":             {"device:" + clientID(serial)},
		"openid.ns.pape":                   {"http://specs.openid.net/extensions/pape/1.0"},
		"marketPlaceId":                    {m.MarketplaceID},
		"openid.oa2.scope":                 {"device_auth_access"},
		"forceMobileLayout":                {"true"},
		"openid.ns":                        {"http://specs.openid.net/auth/2.0"},
		"openid.pape.max_auth_age":         {"0"},
	}
	return "https://www.amazon." + m.Domain + "/ap/signin?" + q.Encode()
}

func authorizationCode(redirect string) (string, error) {
	redirect = strings.TrimSpace(redirect)
	if redirect == "" {
		return "", fmt.Errorf("redirect URL is empty")
	}
	u, err := url.Parse(redirect)
	if err != nil {
		return "", fmt.Errorf("parse redirect URL: %w", err)
	}
	code := u.Query().Get("openid.oa2.authorization_code")
	if code == "" {
		// Some browsers paste the query string alone.
		if q, qerr := url.ParseQuery(strings.TrimPrefix(redirect, "?")); qerr == nil {
			code = q.Get("openid.oa2.authorization_code")
		}
	}
	if code == "" {
		return "", fmt.Errorf("redirect URL is missing openid.oa2.authorization_code")
	}
	return code, nil
}
