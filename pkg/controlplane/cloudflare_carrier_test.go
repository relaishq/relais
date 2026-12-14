package controlplane

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudflareCarrierMintSelectsUDP4AndCoversLifetime(t *testing.T) {
	for _, tc := range []struct {
		name string
		life time.Duration
		ttl  int
	}{
		{"short", 15 * time.Minute, 1800},
		{"long", 2*time.Hour + time.Millisecond, 7261},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/v1/turn/keys/test-key/credentials/generate-ice-servers", r.URL.Path)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				b, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, fmt.Sprintf(`{"ttl":%d}`, tc.ttl), string(b))
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"iceServers":[
					{"urls":"turn:127.0.0.10:3478?transport=udp"},
					{"urls":["stun:127.0.0.2:3478","turn:127.0.0.3:53?transport=udp","turn:127.0.0.4:3478?transport=tcp","turns:127.0.0.5:3478?transport=tcp"],"username":"wrong","credential":"wrong"},
					{"urls":["turn:127.0.0.6:3478?transport=udp"],"username":"worker","credential":"temporary"}]}`)
			}))
			t.Cleanup(fake.Close)
			p, err := NewCloudflareCarrierCredentials("test-key", "test-token", tc.life)
			require.NoError(t, err)
			p.baseURL = fake.URL
			cfg, err := p.Mint(t.Context(), sessionstore.WakeReservation{})
			require.NoError(t, err)
			require.Equal(t, netip.MustParseAddrPort("127.0.0.6:3478"), cfg.Server)
			require.Equal(t, "worker", cfg.Username)
			require.Equal(t, "temporary", cfg.Password)
		})
	}
}

func TestCloudflareCarrierMintRedactsFailures(t *testing.T) {
	const secret = "fixture-secret"
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("credential request followed redirect") }))
	t.Cleanup(redirect.Close)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"refusal", http.StatusBadRequest, secret}, {"redirect", http.StatusTemporaryRedirect, secret},
		{"malformed", http.StatusCreated, secret}, {"no_udp", http.StatusCreated, `{"iceServers":[{"urls":"turn:127.0.0.1:9999","username":"key-id","credential":"fixture-secret"}]}`},
		{"unavailable", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", redirect.URL)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			p, err := NewCloudflareCarrierCredentials("key-id", secret, time.Hour)
			require.NoError(t, err)
			p.baseURL = fake.URL
			if tc.status == 0 {
				fake.Close()
			} else {
				t.Cleanup(fake.Close)
			}
			cfg, err := p.Mint(t.Context(), sessionstore.WakeReservation{})
			require.Error(t, err)
			require.Empty(t, cfg)
			for _, s := range []string{secret, "key-id", fake.URL, redirect.URL, "http://"} {
				require.NotContains(t, err.Error(), s)
			}
			require.Equal(t, "[redacted] [redacted]", fmt.Sprintf("%v %#v", p, p))
		})
	}
}
