package handlers_test

import (
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/weeb-vip/gateway-proxy/config"
	"github.com/weeb-vip/gateway-proxy/internal/handlers"
	"github.com/weeb-vip/gateway-proxy/internal/jwt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

type resultFactory func(token string) (*jwt.ParsedJWT, error)
type mockParser struct {
	token         *jwt.ParsedJWT
	err           error
	resultFactory resultFactory
}

func (r mockParser) Parse(token string) (*jwt.ParsedJWT, error) {
	if r.resultFactory != nil {
		return r.resultFactory(token)
	}
	return r.token, r.err
}

func TestGetProxy(t *testing.T) {
	t.Run("it changes the host to target host", func(t *testing.T) {
		request := httptest.NewRequest("GET", "/", nil)
		request.URL.Host = "https://example.com"
		request.Header.Set("User-Agent", "my-application")
		proxyURL, _ := url.Parse("http://localhost:8080")
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL}, mockParser{}).Director(request)

		assert.Equal(t, "localhost:8080", request.URL.Host)
	})
	t.Run("adds x-user-agent", func(t *testing.T) {
		request := httptest.NewRequest("GET", "/", nil)
		request.Header.Set("User-Agent", "my-application")
		proxyURL, _ := url.Parse("http://localhost:8080")
		handlers.GetProxy(&config.Config{ProxyAddress: "http://localhost:8080", ProxyURL: proxyURL}, mockParser{}).Director(request)

		assert.Equal(t, "my-application", request.Header.Get("x-user-agent"))
	})
	t.Run("adds x-remote-ip", func(t *testing.T) {
		request := httptest.NewRequest("GET", "/", nil)
		request.Header.Add("x-forwarded-for", "192.168.1.1")
		proxyURL, _ := url.Parse("http://localhost:8080")
		handlers.GetProxy(&config.Config{ProxyAddress: "http://localhost:8080", ProxyURL: proxyURL}, mockParser{}).Director(request)

		assert.Equal(t, "192.168.1.1", request.Header.Get("x-remote-ip"))
	})
	t.Run("adds user agent of proxy", func(t *testing.T) {
		request := httptest.NewRequest("GET", "/", nil)
		request.Header.Add("user-agent", "my-agent")
		request.Header.Add("x-forwarded-for", "192.168.1.1")
		proxyURL, _ := url.Parse("http://localhost:8080")
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL, Version: "x.y.z"}, mockParser{}).Director(request)

		assert.Equal(t, "my-agent", request.Header.Get("x-user-agent"))
		assert.Equal(t, fmt.Sprintf("reverse-proxy/%s", "x.y.z"), request.UserAgent())
	})

	t.Run("passes correct token into JWT parser and adds correct information to request headers", func(t *testing.T) {
		request := httptest.NewRequest("GET", "/", nil)
		request.AddCookie(&http.Cookie{Name: "access_token", Value: "123"})
		request.Header.Add("user-agent", "my-agent")
		request.Header.Add("x-forwarded-for", "192.168.1.1")
		proxyURL, _ := url.Parse("http://localhost:8080")
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL, Version: "x.y.z"}, mockParser{resultFactory: func(token string) (*jwt.ParsedJWT, error) {
			if token == "123" {
				return &jwt.ParsedJWT{
					Subject:  getPointer("Subject"),
					Audience: getPointer("Audience"),
					Purpose:  getPointer("Purpose"),
				}, nil
			}
			panic("access token not passed correctly")
		}}).Director(request)

		assert.Equal(t, "Subject", request.Header.Get("x-user-id"))
		assert.Equal(t, "Purpose", request.Header.Get("x-token-purpose"))
		assert.Equal(t, "123", request.Header.Get("x-raw-token"))
	})
}

func getPointer[T any](input T) *T {
	return &input
}

func TestIdentityHeadersCannotBeSupplied(t *testing.T) {
	proxyURL, _ := url.Parse("http://localhost:8080")
	spoofed := func() *http.Request {
		r := httptest.NewRequest("POST", "/graphql", nil)
		r.Header.Set("x-user-id", "victim")
		r.Header.Set("x-token-purpose", "spoofed")
		r.Header.Set("x-raw-token", "spoofed")
		r.Header.Set("x-user-roles", "admin")
		return r
	}
	for _, mode := range []string{"both", "cookie", "header"} {
		t.Run("no token, auth mode "+mode, func(t *testing.T) {
			r := spoofed()
			handlers.GetProxy(&config.Config{ProxyURL: proxyURL, AuthMode: mode}, mockParser{}).Director(r)
			assert.Empty(t, r.Header.Values("x-user-id"))
			assert.Empty(t, r.Header.Values("x-token-purpose"))
			assert.Empty(t, r.Header.Values("x-raw-token"))
			assert.Empty(t, r.Header.Values("x-user-roles"))
		})
	}
	t.Run("a token that does not parse", func(t *testing.T) {
		r := spoofed()
		r.Header.Set("Authorization", "Bearer not-a-jwt")
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL}, mockParser{err: fmt.Errorf("bad token")}).Director(r)
		assert.Empty(t, r.Header.Values("x-user-id"))
		assert.Empty(t, r.Header.Values("x-raw-token"))
		assert.Empty(t, r.Header.Values("x-user-roles"))
	})
	t.Run("a valid token replaces the supplied value", func(t *testing.T) {
		r := spoofed()
		r.Header.Set("Authorization", "Bearer good")
		sub := "real-user"
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL}, mockParser{token: &jwt.ParsedJWT{Subject: &sub}}).Director(r)
		assert.Equal(t, []string{"real-user"}, r.Header.Values("x-user-id"))
		assert.Empty(t, r.Header.Values("x-token-purpose"))
		assert.Empty(t, r.Header.Values("x-user-roles"), "a token without roles grants none")
	})
}

func TestUserRolesHeader(t *testing.T) {
	proxyURL, _ := url.Parse("http://localhost:8080")
	direct := func(parser jwt.Parser, mutate func(r *http.Request)) *http.Request {
		r := httptest.NewRequest("POST", "/graphql", nil)
		r.Header.Set("x-user-roles", "admin,superuser")
		if mutate != nil {
			mutate(r)
		}
		handlers.GetProxy(&config.Config{ProxyURL: proxyURL}, parser).Director(r)
		return r
	}
	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer good") }
	sub := "user-1"

	t.Run("a valid token with roles sets them comma-separated", func(t *testing.T) {
		r := direct(mockParser{token: &jwt.ParsedJWT{Subject: &sub, Roles: []string{"admin", "other"}}}, bearer)
		assert.Equal(t, []string{"admin,other"}, r.Header.Values("x-user-roles"))
		assert.Equal(t, "user-1", r.Header.Get("x-user-id"))
	})
	t.Run("a valid token without roles strips the supplied header", func(t *testing.T) {
		r := direct(mockParser{token: &jwt.ParsedJWT{Subject: &sub}}, bearer)
		assert.Empty(t, r.Header.Values("x-user-roles"))
		assert.Equal(t, "user-1", r.Header.Get("x-user-id"))
	})
	t.Run("a valid token whose roles claim was malformed strips the supplied header", func(t *testing.T) {
		// The parser reduces a malformed claim to no roles.
		r := direct(mockParser{token: &jwt.ParsedJWT{Subject: &sub, Roles: []string{}}}, bearer)
		assert.Empty(t, r.Header.Values("x-user-roles"))
		assert.Equal(t, "user-1", r.Header.Get("x-user-id"))
	})
	t.Run("an invalid token strips the supplied header", func(t *testing.T) {
		r := direct(mockParser{err: fmt.Errorf("bad token")}, bearer)
		assert.Empty(t, r.Header.Values("x-user-roles"))
		assert.Empty(t, r.Header.Values("x-user-id"))
	})
	t.Run("no token strips the supplied header", func(t *testing.T) {
		r := direct(mockParser{}, nil)
		assert.Empty(t, r.Header.Values("x-user-roles"))
	})
	t.Run("a supplied header in another case is stripped too", func(t *testing.T) {
		r := direct(mockParser{token: &jwt.ParsedJWT{Subject: &sub}}, func(r *http.Request) {
			r.Header["X-USER-ROLES"] = []string{"admin"}
			r.Header.Add("X-User-Roles", "root")
			bearer(r)
		})
		assert.Empty(t, r.Header.Values("x-user-roles"))
	})
}
