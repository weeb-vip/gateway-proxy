package jwt

import (
	"github.com/golang-jwt/jwt/v4"
	"github.com/weeb-vip/gateway-proxy/internal/poller"
)

type customClaims struct {
	jwt.RegisteredClaims
	Purpose *string `json:"purpose"`
	// Roles is decoded loosely: a token whose roles claim is the wrong
	// shape is still a valid token, it just carries no roles. See
	// normalizeRoles.
	Roles any `json:"roles"`
}

type ParsedJWT struct {
	Subject  *string
	Audience *string
	Purpose  *string
	// Roles are the token's role names, lowercased and deduplicated, in
	// the order the token lists them. Empty when the token has none.
	Roles []string
}

type Parser interface {
	Parse(token string) (*ParsedJWT, error)
}

type parser struct {
	keyManager poller.KeyManager
}
