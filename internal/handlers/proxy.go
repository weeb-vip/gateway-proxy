package handlers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/weeb-vip/gateway-proxy/config"
	"github.com/weeb-vip/gateway-proxy/internal/jwt"
	"github.com/weeb-vip/gateway-proxy/internal/logger"
	"go.opentelemetry.io/otel/propagation"
	"net/http"
	"net/http/httputil"
	"strings"
)

func GetProxy(config *config.Config, jwtParser jwt.Parser) *httputil.ReverseProxy {
	edge := EdgeCache{TTLSeconds: config.EdgeCacheTTLSeconds, SWRSeconds: config.EdgeCacheSWRSeconds, Origin: PrimaryOrigin(config)}
	cacheControl := setCacheControl(edge)
	modify := func(resp *http.Response) error {
		_ = setNoIndex(resp)
		return cacheControl(resp)
	}
	return &httputil.ReverseProxy{ModifyResponse: modify, Director: func(request *http.Request) {
		request.URL.Scheme = "http"
		request.URL.Host = config.ProxyURL.Host
		addUserAgentHeader(request, config)
		addRemoteIP(request)
		addJWTData(request, jwtParser, config.AuthMode)
		addTraceHeaders(request)
		// No header dump here any more: it wrote every request's cookie and
		// x-raw-token to stdout, which is the pod log.
		if config.OverrideOrigin != nil && request.Header.Get("Origin") != *config.OverrideOrigin {
			request.Header.Set("Origin", *config.OverrideOrigin)
		}
	}}
}

// identityHeaders are the headers this proxy derives from a verified token.
// Subgraphs trust them as-is (user-service reads x-user-id as "who is
// signed in"), and the router forwards every request header, so a value a
// client sent must never survive to the router: it is removed before
// anything else, and only a token that parses puts it back.
var identityHeaders = []string{"x-user-id", "x-token-purpose", "x-raw-token", "x-user-roles"}

func stripIdentityHeaders(request *http.Request) {
	for _, h := range identityHeaders {
		request.Header.Del(h)
	}
}

func addJWTData(request *http.Request, parser jwt.Parser, authMode string) {
	stripIdentityHeaders(request)

	var token string

	switch authMode {
	case "cookie":
		// Only check cookie
		accessTokenCookie, err := request.Cookie("access_token")
		if err != nil {
			return
		}
		token = accessTokenCookie.Value
	case "header":
		// Only check Authorization header
		authorizationHeader := request.Header.Get("Authorization")
		if authorizationHeader != "" && strings.HasPrefix(authorizationHeader, "Bearer ") {
			token = authorizationHeader[len("Bearer "):]
		}
	default: // "both" or any other value defaults to both
		// First, try to get token from Authorization header
		authorizationHeader := request.Header.Get("Authorization")
		if authorizationHeader != "" && strings.HasPrefix(authorizationHeader, "Bearer ") {
			token = authorizationHeader[len("Bearer "):]
		} else {
			// Fallback to cookie if Authorization header is not present
			accessTokenCookie, err := request.Cookie("access_token")
			if err != nil {
				return
			}
			token = accessTokenCookie.Value
		}
	}

	if token == "" {
		return
	}

	info, err := parser.Parse(token)
	if err != nil {
		// Without this a rejected token is indistinguishable from no token:
		// the subgraph just says "sign in". The reason and key id only;
		// never the token.
		log := logger.FromCtx(request.Context())
		log.Warn().
			Err(err).
			Str("kid", tokenKeyID(token)).
			Msg("access token rejected")
		return
	}
	if info.Subject != nil {
		request.Header.Set("x-user-id", *info.Subject)
	}
	if info.Purpose != nil {
		request.Header.Set("x-token-purpose", *info.Purpose)
	}
	if len(info.Roles) > 0 {
		request.Header.Set("x-user-roles", strings.Join(info.Roles, ","))
	}
	request.Header.Add("x-raw-token", token)
}

// tokenKeyID reads the kid from a JWT's header without verifying anything,
// for logging only.
func tokenKeyID(token string) string {
	header, _, ok := strings.Cut(token, ".")
	if !ok {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return ""
	}
	var h struct {
		Kid string `json:"kid"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return ""
	}
	return h.Kid
}

func addRemoteIP(request *http.Request) {
	request.Header.Set("x-remote-ip", request.Header.Get("x-forwarded-for"))
	request.Header.Del("x-forwarded-for")
}

func addTraceHeaders(request *http.Request) {
	// Inject trace context into outgoing request headers
	propagator := propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
	propagator.Inject(request.Context(), propagation.HeaderCarrier(request.Header))
}

func addUserAgentHeader(request *http.Request, cfg *config.Config) {
	request.Header.Set("x-user-agent", request.UserAgent())
	request.Header.Del("User-Agent")
	request.Header.Set("User-Agent", fmt.Sprintf("reverse-proxy/%s", cfg.Version))
}

// PrimaryOrigin is the site's own origin: the first CORS allowed origin,
// unless that is a wildcard. It is the one origin a shared answer is for.
func PrimaryOrigin(cfg *config.Config) string {
	if len(cfg.CORSAllowedOrigins) == 0 || cfg.CORSAllowedOrigins[0] == "*" {
		return ""
	}
	return cfg.CORSAllowedOrigins[0]
}
