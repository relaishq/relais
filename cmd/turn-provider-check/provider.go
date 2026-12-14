//go:build turnspike

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pion/stun/v4"
	"github.com/relaishq/relais/pkg/mediaworker"
)

const cloudflare = "https://rtc.live.cloudflare.com"

type provider struct {
	base, key, token string
	label            string
	diag             *diagnostics
}

func loadProvider(base, path string) (provider, error) {
	if base != cloudflare {
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return provider{}, errors.New("custom provider must be a loopback HTTP origin")
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return provider{}, errors.New("cannot open provider key file")
	}
	defer f.Close()
	p := provider{base: base}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		var dst *string
		switch strings.TrimSpace(key) {
		case "CF_TURN_KEY_ID":
			dst = &p.key
		case "CF_TURN_API_TOKEN":
			dst = &p.token
		default:
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[0] == v[len(v)-1] {
			v = v[1 : len(v)-1]
		}
		if *dst != "" || v == "" || strings.ContainsAny(v, " \t\r\n") {
			return provider{}, errors.New("invalid provider key file")
		}
		*dst = v
	}
	if sc.Err() != nil || p.key == "" || p.token == "" {
		return provider{}, errors.New("provider key file incomplete")
	}
	return p, nil
}

type credentials struct {
	user, password, turn, stun string
	requested, received        time.Time
	label                      string
	diag                       *diagnostics
}

var apiClient = &http.Client{
	Timeout:       5 * time.Second,
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Never return a URL, request error, raw HTTP body or TURN error reason.
func (p provider) post(ctx context.Context, suffix, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/v1/turn/keys/"+url.PathEscape(p.key)+suffix, strings.NewReader(body))
	if err != nil {
		return nil, errors.New("credential request invalid")
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := apiClient.Do(req)
	if err != nil {
		return nil, errors.New("credential service unavailable")
	}
	return res, nil
}

type iceURLs []string

func (u *iceURLs) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*u = []string{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(u))
}

func (p provider) mint(ctx context.Context, ttl int) (credentials, error) {
	record := mintRecord{Probe: p.label, TTL: ttl}
	if p.diag != nil {
		defer func() { p.diag.Mints = append(p.diag.Mints, record) }()
	}
	requested := time.Now()
	res, err := p.post(ctx, "/credentials/generate-ice-servers", fmt.Sprintf(`{"ttl":%d}`, ttl))
	if err != nil {
		return credentials{}, err
	}
	defer res.Body.Close()
	record.HTTP = res.StatusCode
	if res.StatusCode != http.StatusCreated {
		p.mintError(res.Body, &record)
		return credentials{}, fmt.Errorf("mint HTTP %d (requested TTL %ds)", res.StatusCode, ttl)
	}
	var payload struct {
		ICEServers []struct {
			URLs                 iceURLs
			Username, Credential string
		}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&payload) != nil {
		return credentials{}, errors.New("invalid ICE server response")
	}
	c := credentials{requested: requested, received: time.Now(), diag: p.diag, label: p.label}
	for _, s := range payload.ICEServers {
		if p.diag != nil {
			p.diag.secrets = append(p.diag.secrets, s.Username, s.Credential)
		}
		for _, raw := range s.URLs {
			u, err := stun.ParseURI(raw)
			if err != nil || u.Proto != stun.ProtoTypeUDP || u.Port <= 0 || u.Port > 65535 {
				continue
			}
			if p.base != cloudflare && !net.ParseIP(u.Host).IsLoopback() {
				continue
			}
			addr := net.JoinHostPort(u.Host, strconv.Itoa(u.Port))
			switch u.Scheme {
			case stun.SchemeTypeTURN:
				if s.Username != "" && s.Credential != "" && (c.turn == "" || u.Port == 3478) {
					c.turn, c.user, c.password = addr, s.Username, s.Credential
				}
			case stun.SchemeTypeSTUN:
				if c.stun == "" || u.Port == 3478 {
					c.stun = addr
				}
			}
		}
	}
	if c.turn == "" {
		return credentials{}, errors.New("no usable UDP TURN service")
	}
	if c.stun == "" && p.base == cloudflare {
		c.stun = "stun.cloudflare.com:3478"
	}
	if c.stun == "" {
		return credentials{}, errors.New("no usable STUN service")
	}
	return c, nil
}

func (p provider) revoke(ctx context.Context, c credentials) (int, error) {
	res, err := p.post(ctx, "/credentials/"+url.PathEscape(c.user)+"/revoke", "")
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	return res.StatusCode, nil
}

func (p provider) eligible(a netip.Addr) bool {
	return p.base != cloudflare && a.IsLoopback() || p.base == cloudflare && mediaworker.SpikePublicIPv4(a)
}
