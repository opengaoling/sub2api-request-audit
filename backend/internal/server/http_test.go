//go:build unit

package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestConfigureTrustedProxies_DefaultLoopbackAndCloudflareHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	configureTrustedProxies(r, &config.Config{})
	r.GET("/ip", func(c *gin.Context) {
		c.String(http.StatusOK, ip.GetTrustedClientIP(c))
	})

	t.Run("loopback_ipv4_caddy_behind_cloudflare", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("CF-Connecting-IP", "167.114.1.2")
		req.Header.Set("X-Forwarded-For", "167.114.1.2, 172.70.1.1")
		req.Header.Set("X-Real-IP", "172.70.1.1")
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "167.114.1.2", w.Body.String())
	})

	t.Run("loopback_ipv6_caddy_direct_without_cloudflare", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = "[::1]:54321"
		req.Header.Set("X-Forwarded-For", "167.114.1.2")
		req.Header.Set("X-Real-IP", "167.114.1.2")
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "167.114.1.2", w.Body.String())
	})

	t.Run("untrusted_direct_peer_cannot_spoof_headers", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ip", nil)
		req.RemoteAddr = "9.9.9.9:54321"
		req.Header.Set("CF-Connecting-IP", "167.114.1.2")
		req.Header.Set("X-Forwarded-For", "167.114.1.2")
		req.Header.Set("X-Real-IP", "167.114.1.2")
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "9.9.9.9", w.Body.String())
	})
}

func TestConfigureTrustedProxies_ExplicitCIDR(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	configureTrustedProxies(r, &config.Config{
		Server: config.ServerConfig{
			TrustedProxies: []string{"172.16.0.0/12"},
		},
	})
	r.GET("/ip", func(c *gin.Context) {
		c.String(http.StatusOK, ip.GetTrustedClientIP(c))
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "172.18.0.2:44321"
	req.Header.Set("CF-Connecting-IP", "167.114.1.2")
	req.Header.Set("X-Real-IP", "172.70.1.1")
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "167.114.1.2", w.Body.String())
}
