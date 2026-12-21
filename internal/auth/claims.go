package auth

import (
	"errors"
	"fmt"
	"time"

	"monstrobook/internal/ids"

	"github.com/golang-jwt/jwt/v5"
)

// Credential kinds, the "type" claim of TokenManager.js.
const (
	typeAccess  = "access"
	typeRefresh = "refresh"
	typeAPI     = "api"
	typeAPIKey  = "apiKey" // older spelling of typeAPI that is still accepted
)

// ErrExpired reports a token whose exp has passed. Socket auth words its
// failure message from it.
var ErrExpired = errors.New("token expired")

// errInvalidToken wraps every token failure.
var (
	errInvalidToken = errors.New("invalid token")
)

// Claims is the payload of every credential the server signs, in the layout
// the TypeScript server uses: HS256 over one secret. Access and refresh
// tokens carry the user, jti and exp; API keys carry keyId and name (with
// optional exp). Dates are the standard registered claims.
type Claims struct {
	jwt.RegisteredClaims
	UserID   string `json:"userId,omitempty"`
	Username string `json:"username,omitempty"`
	Type     string `json:"type,omitempty"`
	KeyID    string `json:"keyId,omitempty"`
	Name     string `json:"name,omitempty"`
}

func (c Claims) isAPIKey() bool { return c.Type == typeAPI || c.Type == typeAPIKey }

// isBearerAccess matches TokenManager.isBearerAccessTokenPayload: an access
// token must carry type "access", a userId, and a non-zero exp.
func (c Claims) isBearerAccess() bool {
	return c.Type == typeAccess && c.UserID != "" && c.ExpiresAt != nil && c.ExpiresAt.Unix() > 0
}

// sign issues the HS256 token for claims.
func sign(secret []byte, claims Claims) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(secret)
}

// parse verifies token at time now: signature, HS256 only, exp and nbf. A
// token must be a valid access token (type "access" with userId and non-zero
// exp), a refresh token (type "refresh"), or an API key (with keyId). Legacy
// typeless or non-expiring user tokens are rejected.
func parse(secret []byte, token string, now time.Time) (Claims, error) {
	var claims Claims
	if token == "" {
		return claims, errInvalidToken
	}
	_, err := jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}), jwt.WithTimeFunc(func() time.Time { return now })).
		ParseWithClaims(token, &claims, func(*jwt.Token) (any, error) { return secret, nil })
	validKind := claims.isBearerAccess() || claims.Type == typeRefresh || (claims.isAPIKey() && claims.KeyID != "")
	switch {
	case err != nil && !errors.Is(err, jwt.ErrTokenExpired):
		return Claims{}, fmt.Errorf("%w: %w", errInvalidToken, err)
	case !validKind:
		return Claims{}, errInvalidToken
	case errors.Is(err, jwt.ErrTokenExpired):
		return Claims{}, ErrExpired
	}
	return claims, nil
}

// sessionToken issues an access or refresh token for a user.
func (s *Service) sessionToken(kind, userID, username string, ttl time.Duration) (string, error) {
	jti, err := ids.New()
	if err != nil {
		return "", fmt.Errorf("token id: %w", err)
	}
	now := time.Now()
	return sign(s.secret, Claims{
		RegisteredClaims: jwt.RegisteredClaims{ID: jti, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(ttl))},
		UserID:           userID, Username: username, Type: kind,
	})
}

// apiKeyToken issues the bearer token of an API key; a zero expires never
// expires.
func (s *Service) apiKeyToken(keyID, name string, expires time.Time) (string, error) {
	claims := Claims{RegisteredClaims: jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(time.Now())}, KeyID: keyID, Name: name, Type: typeAPI}
	if !expires.IsZero() {
		claims.ExpiresAt = jwt.NewNumericDate(expires)
	}
	return sign(s.secret, claims)
}
