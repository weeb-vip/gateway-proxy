package jwt

import (
	"errors"
	"fmt"
	"github.com/golang-jwt/jwt/v4"
	"github.com/weeb-vip/gateway-proxy/internal/poller"
	"strings"
)

func (p parser) Parse(token string) (*ParsedJWT, error) {
	claims := &customClaims{}
	t, err := jwt.ParseWithClaims(token, claims, p.keyFunc)
	if err != nil {
		return nil, err
	}
	if !t.Valid {
		return nil, errors.New("invalid token")
	}

	return &ParsedJWT{
		Subject:  &claims.Subject,
		Audience: &claims.Audience[0],
		Purpose:  claims.Purpose,
		Roles:    normalizeRoles(claims.Roles),
	}, nil
}

// normalizeRoles turns the raw roles claim into a clean list. Anything but
// a JSON array yields no roles; entries that are not non-empty strings are
// skipped; names are trimmed, lowercased and deduplicated. Commas are
// dropped too, since the list travels as one comma-separated header.
func normalizeRoles(raw any) []string {
	list, ok := raw.([]any)
	if !ok {
		return nil
	}
	var roles []string
	seen := map[string]bool{}
	for _, entry := range list {
		name, ok := entry.(string)
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || strings.Contains(name, ",") || seen[name] {
			continue
		}
		seen[name] = true
		roles = append(roles, name)
	}
	return roles
}

func (p parser) keyFunc(token *jwt.Token) (any, error) {
	if token.Method.Alg() != jwt.SigningMethodRS256.Alg() {
		return nil, fmt.Errorf("expected signing method: %s, got: %s", jwt.SigningMethodRS256.Alg(), token.Method.Alg())
	}
	err := token.Claims.Valid()
	if err != nil {
		return nil, err
	}
	keyID := token.Header["kid"]
	if keyID == nil || keyID.(string) == "" {
		return nil, errors.New("no kid in jwt")
	}
	key, err := p.keyManager.FindKeyByID(keyID.(string))
	if err != nil {
		return nil, errors.New("couldn't retrieve the signing key")
	}

	rsaKey, err := jwt.ParseRSAPublicKeyFromPEM([]byte(key.Body))
	if err != nil {
		return nil, errors.New("public key malformed")
	}

	return rsaKey, nil
}

func NewParser(keyManager poller.KeyManager) Parser {
	return parser{keyManager: keyManager}
}
