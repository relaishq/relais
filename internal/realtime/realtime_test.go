package realtime_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/relaishq/relais/internal/realtime"
)

func opus(framing string) realtime.AudioFormat {
	return realtime.AudioFormat{Encoding: realtime.EncodingOpus, Framing: framing, Channels: 1}
}

// Gate 10, interface half: a PCM declaration fails the startup check with
// codec_unsupported; there is no codec plug-in.
func TestCapabilitiesRefusePCMAndImages(t *testing.T) {
	valid := realtime.Capabilities{Input: opus(realtime.FramingRTP), Output: opus(realtime.FramingRaw), Commands: []realtime.CommandKind{realtime.CommandClose}}
	if err := realtime.ValidateCapabilities(valid); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*realtime.Capabilities){
		"pcm input":   func(c *realtime.Capabilities) { c.Input.Encoding = "pcm16" },
		"g711 output": func(c *realtime.Capabilities) { c.Output.Encoding = "g711_ulaw" },
		"jpeg video":  func(c *realtime.Capabilities) { c.Video = []realtime.VideoFormat{{Encoding: "jpeg"}} },
		"h264 mode 0": func(c *realtime.Capabilities) {
			c.Video = []realtime.VideoFormat{{Encoding: realtime.EncodingH264, PacketizationMode: 0, Profiles: []string{"42e0"}, MaxLevel: "1f"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := valid
			mutate(&c)
			var f *realtime.Failure
			if err := realtime.ValidateCapabilities(c); !errors.As(err, &f) || f.Reason != realtime.ReasonCodecUnsupported || f.Retryable {
				t.Fatalf("got %v", err)
			}
		})
	}
	for name, mutate := range map[string]func(*realtime.Capabilities){
		"no close":        func(c *realtime.Capabilities) { c.Commands = nil },
		"bad framing":     func(c *realtime.Capabilities) { c.Input.Framing = "ogg" },
		"bad duration":    func(c *realtime.Capabilities) { c.Output.Durations = []time.Duration{7 * time.Millisecond} },
		"unknown command": func(c *realtime.Capabilities) { c.Commands = append(c.Commands, "tool_call") },
	} {
		t.Run(name, func(t *testing.T) {
			c := valid
			mutate(&c)
			if err := realtime.ValidateCapabilities(c); !errors.Is(err, realtime.ErrInvalidCapabilities) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestFailureClasses(t *testing.T) {
	for reason, retry := range map[string]bool{
		realtime.ReasonConnectionLost: true, realtime.ReasonExpired: true, realtime.ReasonRemoteHangup: true,
		realtime.ReasonProviderError: true, realtime.ReasonNetwork: true, realtime.ReasonBillingUncertain: true,
		realtime.ReasonRateLimited: true, realtime.ReasonContent: false, realtime.ReasonRejected: false,
		realtime.ReasonAuth: false, realtime.ReasonCodecUnsupported: false,
	} {
		if f := realtime.NewFailure(reason, ""); f.Retryable != retry || f.Code != realtime.CodeUnknown {
			t.Fatalf("%s: %+v", reason, f)
		}
	}
	for status, want := range map[int]string{400: realtime.ReasonRejected, 401: realtime.ReasonAuth, 403: realtime.ReasonAuth,
		429: realtime.ReasonRateLimited, 500: realtime.ReasonProviderError, 503: realtime.ReasonProviderError, 307: realtime.ReasonRejected} {
		if f := realtime.HTTPFailure(status, ""); f.Reason != want {
			t.Fatalf("%d: %+v", status, f)
		}
	}
	table := realtime.CodeTable{"invalid_model": "rejected_model"}
	if table.Map("invalid_model") != "rejected_model" || table.Map("zq_canary_1") != realtime.CodeUnknown {
		t.Fatal("code table")
	}
}

func TestKeyNeverPrints(t *testing.T) {
	const secret = "sk-canary-key-77aa"
	k := realtime.NewKey(secret)
	type holder struct{ Key realtime.Key }
	var logs strings.Builder
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("k", "key", k, "holder", holder{k})
	b, _ := json.Marshal(holder{k})
	all := fmt.Sprintf("%v %+v %#v %s %q %x", k, holder{k}, holder{k}, k, k, k) + string(b) + logs.String()
	if strings.Contains(all, secret) || !strings.Contains(all, "[redacted]") {
		t.Fatal(all)
	}
	h := http.Header{}
	k.SetAuthorization(h)
	if h.Get("Authorization") != "Bearer "+secret {
		t.Fatal("authorization header")
	}
}

func TestEndpointPinning(t *testing.T) {
	for _, raw := range []string{"http://api.example", "https://user@api.example", "https://api.example/v1", "https://api.example?x=1", "ftp://api.example"} {
		if _, err := realtime.ParseEndpoint(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, raw := range []string{"http://localhost:80", "http://10.0.0.1:80", "http://api.example"} {
		if _, err := realtime.LoopbackTestEndpoint(raw); err == nil {
			t.Fatalf("test option accepted %s", raw)
		}
	}
	e, err := realtime.ParseEndpoint("https://api.example")
	if err != nil {
		t.Fatal(err)
	}
	if e.URL("/v1/live/sessions") != "https://api.example/v1/live/sessions" || e.Loopback() {
		t.Fatal(e.URL("/v1/live/sessions"))
	}
	// The client refuses a request to any other origin before sending it.
	req, _ := http.NewRequest(http.MethodGet, "https://other.example/x", nil)
	if _, err := e.HTTPClient(time.Second).Do(req); !errors.Is(err, realtime.ErrEndpoint) {
		t.Fatalf("other origin: %v", err)
	}
}

func TestICEDestinations(t *testing.T) {
	public, _ := realtime.ParseEndpoint("https://api.example")
	loop, _ := realtime.LoopbackTestEndpoint("http://127.0.0.1:1")
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.169.254", "100.64.0.1", "224.0.0.1", "0.0.0.0", "::1", "fe80::1", "fd00::1", "ff02::1"} {
		if public.AllowedRemote(net.ParseIP(ip)) {
			t.Fatalf("public endpoint allowed %s", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700::1111"} {
		if !public.AllowedRemote(net.ParseIP(ip)) || !realtime.PublicUnicast(netip.MustParseAddr(ip)) {
			t.Fatalf("public endpoint refused %s", ip)
		}
	}
	if !loop.AllowedRemote(net.ParseIP("127.0.0.1")) || loop.AllowedRemote(net.ParseIP("169.254.169.254")) {
		t.Fatal("loopback test option")
	}
}
