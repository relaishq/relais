package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func captureRegistrationLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })
	return &buf
}

func TestFirstRegistrationEvidenceComesFromBothVerifiers(t *testing.T) {
	key := workerauth.New()
	for _, mode := range []string{"admitted", "unsigned-heartbeat", "unsigned-inventory", "nonempty-inventory"} {
		t.Run(mode, func(t *testing.T) {
			out := captureRegistrationLog(t)
			p := New(&fakeRelay{}, sessionstore.NewMemory())
			p.ConfigureWorkerRegistration(key, true)
			handler := p.ProcessHandler()
			addr := netip.MustParseAddrPort("127.0.0.1:24573")
			nonces := make(chan string, 2)
			var status http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nonces <- r.Header.Get("X-Relais-Status-Challenge")
				s := mediaworker.WorkerStatus{Instance: "running", Address: addr, InventoryKnown: true}
				if mode == "nonempty-inventory" {
					s.Sessions = 1
				}
				privateapi.Write(w, s)
			})
			if mode != "unsigned-inventory" {
				status = key.StatusHandler("fresh", status)
			}
			server := httptest.NewServer(status)
			defer server.Close()
			body, err := json.Marshal(HeartbeatRequest{HTTPPort: server.Listener.Addr().(*net.TCPAddr).AddrPort().Port(), Instance: "running", Address: addr})
			require.NoError(t, err)
			announce := func() int {
				req := httptest.NewRequest("POST", "/private/workers/fresh/heartbeat", bytes.NewReader(body))
				req.RemoteAddr = "127.0.0.1:45238"
				if mode != "unsigned-heartbeat" {
					key.Authorize(req, "fresh", body)
				}
				rw := httptest.NewRecorder()
				handler.ServeHTTP(rw, req)
				return rw.Code
			}
			if mode != "admitted" {
				require.GreaterOrEqual(t, announce(), 400)
				require.NotContains(t, out.String(), "first-registration")
				return
			}
			require.Equal(t, 200, announce())
			require.Equal(t, 200, announce())
			var event struct {
				Message                                                        string `json:"msg"`
				Process, Registration, Heartbeat, Challenge, Address, Decision string
				Digest                                                         string `json:"verified_nonce_sha256"`
				Inventory, Sessions                                            *int
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &event), "one first admission across two heartbeats")
			require.Equal(t, "first-registration", event.Message)
			require.Equal(t, "verified", event.Heartbeat)
			require.Equal(t, "fresh-verified", event.Challenge)
			require.Equal(t, "admitted", event.Decision)
			require.Equal(t, "fresh", event.Registration)
			require.Equal(t, "running", event.Process)
			require.Equal(t, addr.String(), event.Address)
			require.Equal(t, new(int), event.Inventory)
			require.Equal(t, new(int), event.Sessions)
			nonce := <-nonces
			digest := sha256.Sum256([]byte(nonce))
			require.Equal(t, hex.EncodeToString(digest[:]), event.Digest)
			require.NotContains(t, out.String(), nonce)
		})
	}
}

func TestRegistrationRequiresCapturedInventoryChallenge(t *testing.T) {
	out := captureRegistrationLog(t)
	p := New(&fakeRelay{}, sessionstore.NewMemory())
	p.ConfigureWorkerRegistration(fixtureCredential, true)
	status := mediaworker.WorkerStatus{Instance: "running", Address: netip.MustParseAddrPort("127.0.0.1:24573"), InventoryKnown: true}
	worker := p.HTTPWorker("fresh", "http://127.0.0.1:24132", nil)
	err := p.registerFirstHTTPWorker("fresh", worker, status, "")
	require.Error(t, err)
	require.Empty(t, p.workers)
	require.NotContains(t, out.String(), "first-registration")
}

func TestDialOutAdmissionHasNoFirstRegistrationEvidence(t *testing.T) {
	out := captureRegistrationLog(t)
	t.Run("admit", func(t *testing.T) {
		r := newAdmissionRig(t, nil)
		r.p.ConfigureWorkerRegistration(fixtureCredential, true)
		stream, err := r.openWorker(t, "dynamic", "running", 1, 0, r.addr)
		require.NoError(t, err)
		stream.run(statusHandler()).Close()
	})
	require.NotContains(t, out.String(), "first-registration")
}

type retirementEvidenceStore struct {
	*sessionstore.Memory
	atDelete func()
}

func (s *retirementEvidenceStore) DeleteWorkerRegistration(ctx context.Context, lease sessionstore.ControlLease, name string) error {
	s.atDelete()
	return s.Memory.DeleteWorkerRegistration(ctx, lease, name)
}

func TestRetirementReportsControlContact(t *testing.T) {
	out := captureRegistrationLog(t)
	store := &retirementEvidenceStore{Memory: sessionstore.NewMemory()}
	p := New(&fakeRelay{}, store)
	authorizeLongControl(t, p)
	p.SetRelayReady(true)
	p.ConfigureWorkerRegistration(fixtureCredential, true)
	addr := netip.MustParseAddrPort("127.0.0.1:24573")
	require.NoError(t, p.RegisterObservedWorker("dynamic", p.HTTPWorker("dynamic", "http://127.0.0.1:24132", nil), mediaworker.WorkerStatus{Address: addr, Instance: "dynamic-instance"}))
	w := p.workers["dynamic"]
	heartbeat := time.Now().Add(-4 * time.Minute)
	w.observation.lastHeartbeat = heartbeat
	require.True(t, w.observation.detect(time.Now(), p.config.DeadAfter).newDeath)
	require.True(t, p.recoverWorker(t.Context(), w, time.Now()))
	w.observation.recoveryFinished(true)
	// The last authenticated rejoin contact is newer than the normal heartbeat.
	atDecision := heartbeat.Add(time.Minute)
	w.lastContact = atDecision
	// Make reads on either side of durable removal distinguishable.
	store.atDelete = func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		require.True(t, w.retiring)
		w.lastContact = atDecision.Add(time.Second)
	}
	p.retireDynamicWorkers(t.Context())
	var event struct {
		Message     string    `json:"msg"`
		LastContact time.Time `json:"last_control_contact"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &event))
	require.Equal(t, "registration-retired", event.Message)
	require.True(t, event.LastContact.Equal(atDecision))
}
