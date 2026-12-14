package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

// CloudflareCarrierCredentials keeps the account credential on control. The
// worker receives only a resolved UDP4 endpoint and a per-allocation credential.
type CloudflareCarrierCredentials struct {
	keyID, token, baseURL string
	ttlSeconds            int64
}

func (*CloudflareCarrierCredentials) String() string   { return "[redacted]" }
func (*CloudflareCarrierCredentials) GoString() string { return "[redacted]" }

func NewCloudflareCarrierCredentials(keyID, token string, maxLifetime time.Duration) (*CloudflareCarrierCredentials, error) {
	if keyID == "" || token == "" || maxLifetime <= 0 {
		return nil, errors.New("cold carrier with Cloudflare TURN requires CF_TURN_KEY_ID, CF_TURN_API_TOKEN and a positive carrier maximum lifetime")
	}
	// Mint runs in parallel with launch. Include the whole keyed create window
	// before the allocation's maximum life, and round up fractional seconds.
	seconds := int64(maxLifetime / time.Second)
	if maxLifetime%time.Second != 0 {
		seconds++
	}
	ttl := max(int64(carrierCredentialLifetime/time.Second), seconds+int64(mediaworker.CreateRetryWindow/time.Second))
	return &CloudflareCarrierCredentials{keyID: keyID, token: token, baseURL: "https://rtc.live.cloudflare.com", ttlSeconds: ttl}, nil
}

// An ICE server can advertise one URL or an array of transport alternatives.
type carrierURLs []string

func (urls *carrierURLs) UnmarshalJSON(b []byte) error {
	var single string
	if err := json.Unmarshal(b, &single); err == nil {
		*urls = []string{single}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(urls))
}

const carrierMintTimeout = 5 * time.Second

var carrierMintClient = &http.Client{
	Timeout:       carrierMintTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (p *CloudflareCarrierCredentials) Mint(ctx context.Context, _ sessionstore.WakeReservation) (mediaworker.CarrierConfig, error) {
	var empty mediaworker.CarrierConfig
	// One bound for the request and the TURN host lookup together.
	ctx, cancel := context.WithTimeout(ctx, carrierMintTimeout)
	defer cancel()
	endpoint := p.baseURL + "/v1/turn/keys/" + url.PathEscape(p.keyID) + "/credentials/generate-ice-servers"
	body := strings.NewReader(`{"ttl":` + strconv.FormatInt(p.ttlSeconds, 10) + "}")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return empty, errors.New("invalid TURN credential request")
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := carrierMintClient.Do(req)
	if err != nil {
		return empty, errors.New("TURN credential service unavailable")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusCreated {
		return empty, errors.New("TURN credential request refused")
	}

	var payload struct {
		ICEServers []struct {
			URLs                 carrierURLs
			Username, Credential string
		}
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&payload); err != nil {
		return empty, errors.New("invalid TURN credential response")
	}
	for _, server := range payload.ICEServers {
		if server.Username == "" || server.Credential == "" {
			continue
		}
		for _, raw := range server.URLs {
			u, err := stun.ParseURI(raw)
			if err != nil || u.Scheme != stun.SchemeTypeTURN || u.Proto != stun.ProtoTypeUDP || u.Port != 3478 {
				continue
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", u.Host)
			if err != nil {
				continue
			}
			for _, ip := range ips {
				if ip = ip.Unmap(); ip.Is4() {
					return mediaworker.CarrierConfig{Server: netip.AddrPortFrom(ip, 3478), Username: server.Username, Password: server.Credential}, nil
				}
			}
		}
	}
	return empty, errors.New("no usable UDP4 TURN endpoint on port 3478")
}
