//go:build linux && turnspike

package nettopology

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/relay"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Use the shipped demo page and its normal Start call action. Read the
// receiver counters on that call while its own media element is playing.
const demoBrowserGate = `(() => {
  window.gate={done:false,error:'',samples:[]};
  (async()=>{
    const start=performance.now();
    const call=await relaisDemo.start({source:'pattern'});
    const expected=new URLSearchParams(location.search).get('scenario')==='demo-fallback'?'host':'cold';
    if(call.owner!==expected)throw Error('unexpected media owner: '+call.owner);
    const end=start+20000;
    let first;
    while(performance.now()<end){
      const s=relaisDemo.results().overall;
      const video=s?.video.framesDecoded;
      const audio=s?.audio.totalSamplesReceived-s?.audio.concealedSamples;
      if(!first && Number.isFinite(video) && Number.isFinite(audio))first={video,audio};
      if(first && video>first.video && audio>first.audio){
        const elapsed=performance.now()-start;
        gate.samples.push({event:'demo-media',elapsedMs:elapsed,owner:call.owner});
        if(call.owner==='cold' && elapsed>5000)throw Error('first carrier media exceeded 5 s');
        return;
      }
      await new Promise(r=>setTimeout(r,25));
    }
    throw Error('missing fresh audio or video');
  })().catch(err=>{gate.error=String(err);}).finally(()=>{gate.done=true;});
})()`

func demoWarmWorker(t *testing.T) http.Handler {
	t.Helper()
	store := sessionstore.NewMemory()
	r, err := relay.New(relay.Config{PublicAddr: "10.89.2.2:45486", AdvertiseAddr: netip.MustParseAddrPort("192.0.2.12:45486"), WorkerAddr: "127.0.0.1:0", Owners: store})
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	w, err := mediaworker.New(mediaworker.Config{Name: "host", Relay: &mediaworker.RelayConfig{Addr: r.WorkerAddr(), PublicAddr: r.PublicAddr(), Owners: store}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	require.NoError(t, r.RegisterOwner(w.OwnerID(), w.LocalAddr()))
	return w.SignalingHandler()
}

func runDemoCarrier(t *testing.T, scenario string) {
	t.Helper()
	fallback := scenario == "demo-fallback"
	require.True(t, fallback || scenario == "demo-carrier")
	prefix := os.Getenv("RELAIS_TURN_NS")
	require.NotEmpty(t, prefix)
	stun := netip.MustParseAddrPort("192.0.2.10:3478")
	peer := netip.MustParseAddrPort("192.0.2.2:0")
	if fallback {
		peer = netip.MustParseAddrPort("192.0.2.4:0")
	}
	f := startCarrier(t, prefix+"-inet", stun, netip.MustParseAddrPort("192.0.2.11:0"), netip.MustParseAddrPort("10.89.2.2:0"), peer, homeIP, newLateRelay(t).binding())
	// The fixture supplies demo status and issues a fresh identity per create.
	// Both media paths, the nomination timeout and the retained SSE are real.
	var mu sync.Mutex
	calls := []map[string]string{}
	var warm http.Handler
	if fallback {
		warm = demoWarmWorker(t)
	}
	var nomination *mediaworker.CarrierNomination
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(os.Getenv("RELAIS_DEMO_WEB"))))
	mux.HandleFunc("GET /demo/status", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"selected_agent": "echo", "relayBuffer": "on", "launchId": "netns", "calls": calls})
	})
	mux.HandleFunc("POST /calls", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		hostWait := r.Header.Get("Relais-Cold-Carrier") == "off"
		if !assert.Empty(t, r.Header.Get("Relais-Request-ID")) || !assert.Equal(t, "true", r.Header.Get("Relais-Relay-Change")) ||
			!assert.Equal(t, "true", r.Header.Get("Relais-Media-Progress")) || !assert.Equal(t, "netns", r.Header.Get("X-Relais-Demo-Launch-ID")) ||
			!assert.True(t, len(calls) == 0 && !hostWait || len(calls) == 1 && fallback && hostWait) {
			http.Error(w, "unexpected create", 409)
			return
		}
		owner, handler := "cold", f.handler()
		if hostWait {
			owner, handler = "host", warm
		}
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		id := strings.TrimPrefix(answer.Header().Get("Location"), "/calls/")
		if answer.Code == 201 {
			calls = append(calls, map[string]string{"id": id, "owner": owner})
			if !hostWait {
				var err error
				nomination, err = f.worker.CommitCarrierAnswer(id)
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			}
		}
		for name, values := range answer.Header() {
			w.Header()[name] = values
		}
		w.Header().Set("Relais-Request-ID", fmt.Sprintf("fixture-%d", len(calls)))
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	})
	mux.HandleFunc("GET /calls/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		if fallback {
			// Exercise late subscription: the durable terminal receipt must
			// still be delivered after the failed allocation was released.
			mu.Lock()
			result := nomination
			mu.Unlock()
			if result == nil {
				http.Error(w, "no carrier answer", 409)
				return
			}
			err := result.Wait(r.Context())
			var abandon *mediaworker.CarrierAbandon
			if !errors.As(err, &abandon) || abandon.CallID != r.PathValue("id") {
				http.Error(w, "missing nomination failure", 409)
				return
			}
			if err := f.plane.SpikeReconcileCarrier(r.Context(), abandon.CallID); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		f.handler().ServeHTTP(w, r)
	})
	mux.Handle("/calls/", f.handler())
	require.NoError(t, runCarrierPage(t, prefix, mux, url.Values{"stun": {"stun:" + stun.String()}, "scenario": {scenario}}))
	mu.Lock()
	defer mu.Unlock()
	if fallback {
		require.Len(t, calls, 2)
		require.NotEqual(t, calls[0]["id"], calls[1]["id"])
		record, _, err := f.store.Carrier(t.Context(), calls[0]["id"])
		require.NoError(t, err)
		require.Equal(t, sessionstore.ColdPathUnreachable, record.End)
		require.Zero(t, f.server.AllocationCount())
	} else {
		require.Len(t, calls, 1)
		f.wire.mu.Lock()
		defer f.wire.mu.Unlock()
		require.Positive(t, f.wire.stunReplies)
		require.Positive(t, f.wire.peerChecks)
		require.False(t, f.wire.lastMedia.IsZero())
	}
}
