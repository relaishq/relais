package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/relaishq/relais/internal/privateapi"
	"github.com/relaishq/relais/internal/workerauth"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

func productionFrontend(t *testing.T, upstream http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	private := httptest.NewServer(upstream)
	t.Cleanup(private.Close)
	target, err := url.Parse(private.URL)
	require.NoError(t, err)
	transport := upstreamTransport()
	t.Cleanup(transport.CloseIdleConnections)
	handler, err := signalingHandler(target, testToken, transport, time.Now, newWakeFrontend("", target.String(), transport))
	require.NoError(t, err)
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	return srv, srv.Client()
}

func productionPlane(t *testing.T, store sessionstore.Store) (*controlplane.Plane, *mediaworker.Worker) {
	t.Helper()
	r, err := relay.New(relay.Config{Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	worker, err := mediaworker.New(mediaworker.Config{Name: "0", Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, worker.Close()) })
	require.NoError(t, r.RegisterOwner(worker.OwnerID(), worker.LocalAddr()))
	plane := controlplane.New(r, store)
	require.NoError(t, plane.EnableRestart())
	cred := workerauth.New()
	plane.ConfigureWorkerRegistration(cred, false)
	workerHTTP := httptest.NewServer(cred.StatusHandler("0", worker.PrivateHandler()))
	t.Cleanup(workerHTTP.Close)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- plane.RunManaged(ctx, []controlplane.FixedWorker{{Name: "0", URL: workerHTTP.URL}}) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	relayHTTP := httptest.NewServer(r.PrivateHandler())
	t.Cleanup(relayHTTP.Close)
	remote := &controlplane.RemoteRelay{URL: relayHTTP.URL}
	var registry controlplane.RelayWorkerRegistry
	require.Eventually(t, func() bool {
		if registry.Sync(ctx, plane, remote) != nil {
			return false
		}
		s, err := plane.Status(ctx)
		return err == nil && s.Ready
	}, 8*time.Second, 25*time.Millisecond)
	return plane, worker
}

func TestProductionCallThroughFrontendToRealControlPlane(t *testing.T) {
	plane, worker := productionPlane(t, sessionstore.NewMemory())
	srv, client := productionFrontend(t, plane.Handler())

	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pc.Close()) })
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "test")
	require.NoError(t, err)
	_, err = pc.AddTrack(track)
	require.NoError(t, err)
	echoed := make(chan *rtp.Packet, 1)
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		packet, _, err := remote.ReadRTP()
		if err == nil {
			select {
			case echoed <- packet:
			default:
			}
		}
	})
	connected := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	offer, err := pc.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(pc)
	require.NoError(t, pc.SetLocalDescription(offer))
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
		t.Fatal("ICE gathering timeout")
	}
	resp, answer := request(t, client, http.MethodPost, srv.URL+"/calls", pc.LocalDescription().SDP, testToken)
	require.Equal(t, http.StatusCreated, resp.StatusCode, answer)
	location := resp.Header.Get("Location")
	require.True(t, callPath(location))
	require.NoError(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}))
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("WebRTC connection timeout")
	}
	for seq := uint16(1); seq <= 20; seq++ {
		require.NoError(t, track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(seq) * 960}, Payload: []byte{0xf8, 0xff, 0xfe}}))
		select {
		case packet := <-echoed:
			require.Equal(t, []byte{0xf8, 0xff, 0xfe}, packet.Payload)
			goto received
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("no echoed media through the relay")
received:
	resp, body := request(t, client, http.MethodGet, srv.URL+"/status", "", testToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var status controlplane.Status // Existing callers can still decode the view.
	require.NoError(t, json.Unmarshal([]byte(body), &status))
	require.Len(t, status.Calls, 1)
	require.Equal(t, strings.TrimPrefix(location, "/calls/"), status.Calls[0].ID)
	require.Equal(t, "0", status.Calls[0].Owner)
	require.NotContains(t, body, worker.LocalAddr().String())
	require.NotContains(t, body, "owner_address")
	require.NotContains(t, body, `"address"`)
	resp, body = request(t, client, http.MethodDelete, srv.URL+location, "", testToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = request(t, client, http.MethodGet, srv.URL+"/status", "", testToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &status))
	require.Empty(t, status.Calls)
}

func TestProductionUpstreamFailuresAreSanitized(t *testing.T) {
	for _, name := range []string{"redirect", "bad-status", "large-status", "large-answer", "private-location", "null-status", "empty-status", "private-call-id"} {
		t.Run(name, func(t *testing.T) {
			srv, client := productionFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch name {
				case "redirect":
					w.Header().Set("Location", "http://10.42.0.9/private")
					w.WriteHeader(http.StatusFound)
				case "null-status":
					_, _ = io.WriteString(w, "null")
				case "empty-status":
					_, _ = io.WriteString(w, "{}")
				case "private-call-id":
					_, _ = io.WriteString(w, `{ "workers": [], "calls": [{"id": "10.42.0.9:9300"}], "takeovers": [] }`)
				case "bad-status":
					_, _ = io.WriteString(w, "10.42.0.9 is not JSON")
				case "large-status":
					_, _ = io.WriteString(w, strings.Repeat("x", maxStatusBytes+1))
				case "large-answer":
					privateapi.Write(w, controlplane.ReservedAnswer{ID: "id", Answer: strings.Repeat("x", maxRequestBytes+1)})
				case "private-location":
					privateapi.Write(w, controlplane.ReservedAnswer{ID: "http://10.42.0.9/calls/id", Answer: "answer"})
				}
			}))
			method, path, offer := http.MethodGet, "/status", ""
			if name == "large-answer" || name == "private-location" {
				method, path, offer = http.MethodPost, "/calls", validOffer(t)
			}
			resp, body := request(t, client, method, srv.URL+path, offer, testToken)
			require.Equal(t, http.StatusBadGateway, resp.StatusCode)
			require.NotContains(t, body, "10.42.0.9")
			require.Empty(t, resp.Header.Get("Location"))
		})
	}
}

func TestProductionRelayConfirmationSignaling(t *testing.T) {
	var progressStatus atomic.Int32
	var metadata atomic.Int32 // 0 valid, 1 none (older control), 2 malformed
	server, client := productionFrontend(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/private/reserved-calls":
			var in controlplane.ReservedCall
			require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
			require.True(t, in.Input.RelayChange)
			require.True(t, in.Input.MediaProgress)
			privateapi.Write(w, controlplane.ReservedAnswer{ID: "id", Answer: "answer", RelayChange: true, MediaProgress: true})
		case restartPath(r.URL.Path):
			switch metadata.Load() {
			case 0:
				w.Header().Set("Relais-Relay-Generation", "3")
				w.Header().Set("Relais-Relay-Deadline", "2026-11-04T10:00:15Z")
				w.Header().Set("Relais-Required-Mids", `["0","1"]`)
				w.Header().Set("Relais-Relay-Confirmation", "decode")
			case 2:
				w.Header().Set("Relais-Relay-Generation", "3")
				w.Header().Set("Relais-Relay-Confirmation", "commit")
			}
			w.Header().Set("Content-Type", "application/sdp")
			_, _ = io.WriteString(w, "answer")
		case progressPath(r.URL.Path):
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			body, _ := io.ReadAll(r.Body)
			require.JSONEq(t, `{"generation":3,"decoded_mids":["0","1"]}`, string(body))
			if s := progressStatus.Load(); s != 0 {
				http.Error(w, "upstream detail that must not leak", int(s))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	req, err := http.NewRequest(http.MethodPost, server.URL+"/calls", strings.NewReader(validOffer(t)))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Relais-Relay-Change", "true")
	req.Header.Set("Relais-Media-Progress", "true")
	resp, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, "true", resp.Header.Get("Relais-Relay-Change"))
	require.Equal(t, "true", resp.Header.Get("Relais-Media-Progress"))

	resp, body := request(t, client, http.MethodPost, server.URL+"/calls/id/ice-restart", "offer", testToken)
	require.Equal(t, 200, resp.StatusCode)
	require.Equal(t, "answer", body)
	require.Equal(t, "3", resp.Header.Get("Relais-Relay-Generation"))
	require.Equal(t, "2026-11-04T10:00:15Z", resp.Header.Get("Relais-Relay-Deadline"))
	require.Equal(t, `["0","1"]`, resp.Header.Get("Relais-Required-Mids"))
	require.Equal(t, "decode", resp.Header.Get("Relais-Relay-Confirmation"))
	metadata.Store(1)
	resp, body = request(t, client, http.MethodPost, server.URL+"/calls/id/ice-restart", "offer", testToken)
	require.Equal(t, 200, resp.StatusCode, "an older control's answer still works")
	require.Equal(t, "answer", body)
	require.Empty(t, resp.Header.Get("Relais-Relay-Generation"))
	metadata.Store(2)
	resp, _ = request(t, client, http.MethodPost, server.URL+"/calls/id/ice-restart", "offer", testToken)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "malformed metadata is never forwarded")

	progress := func() *http.Response {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/calls/id/media-progress", strings.NewReader(`{"generation":3,"decoded_mids":["0","1"]}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		data, _ := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NotContains(t, string(data), "upstream detail")
		return resp
	}
	require.Equal(t, http.StatusNoContent, progress().StatusCode)
	for _, status := range []int{http.StatusConflict, http.StatusGone, http.StatusServiceUnavailable, http.StatusRequestEntityTooLarge} {
		progressStatus.Store(int32(status))
		require.Equal(t, status, progress().StatusCode)
	}
	progressStatus.Store(http.StatusTooManyRequests)
	resp = progress()
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("Retry-After"))
	resp, _ = request(t, client, http.MethodGet, server.URL+"/calls/id/media-progress", "", testToken)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	resp, _ = request(t, client, http.MethodPost, server.URL+"/calls/id/media-progress", "", "")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

type fullCreateJournal struct{ *sessionstore.Memory }

func (*fullCreateJournal) BeginWakeCreate(context.Context, sessionstore.ControlLease, sessionstore.WakeReservation, string, json.RawMessage) error {
	return sessionstore.ErrControlLimit
}

func TestProductionCreateJournalLimitReturnsRetryAfter(t *testing.T) {
	plane, worker := productionPlane(t, &fullCreateJournal{sessionstore.NewMemory()})
	srv, client := productionFrontend(t, plane.Handler())
	resp, body := request(t, client, http.MethodPost, srv.URL+"/calls", validOffer(t), testToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("Retry-After"))
	require.Contains(t, body, `"code":"at_capacity"`)
	require.Zero(t, worker.SessionCount())
}
