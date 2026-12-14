//go:build turnspike

package main

import (
	"encoding/json"
	"io"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// One operator invocation executes probes serially. Correlate sockets across
// probes without putting local addresses, provider IPs or secrets in the report.
type diagnostics struct {
	Mints       []mintRecord        `json:"mints"`
	Allocations []*allocationRecord `json:"allocations"`
	locals      map[netip.AddrPort]bool
	tuples      map[[2]netip.AddrPort]bool
	secrets     []string
}

type mintRecord struct {
	Probe           string `json:"probe"`
	TTL             int    `json:"requested_ttl_seconds"`
	HTTP            int    `json:"http_status,omitempty"`
	ProviderCode    string `json:"provider_code,omitempty"`
	ProviderMessage string `json:"provider_message,omitempty"`
}

type allocationRecord struct {
	Probe        string             `json:"probe"`
	ServerFamily string             `json:"resolved_server_family,omitempty"`
	LocalReused  *bool              `json:"local_endpoint_reused,omitempty"`
	TupleReused  *bool              `json:"udp_five_tuple_reused,omitempty"`
	Stage        string             `json:"stage"`
	Kind         string             `json:"failure_kind,omitempty"`
	Code         int                `json:"stun_error_code,omitempty"`
	Challenge    int                `json:"challenge_response_code,omitempty"`
	Permission   []permissionRecord `json:"create_permission,omitempty"`
}

type permissionRecord struct {
	Kind string `json:"result"`
	Code int    `json:"stun_error_code,omitempty"`
}

func (d *diagnostics) socket(r *allocationRecord, local, remote netip.AddrPort) {
	if d.locals == nil {
		d.locals = make(map[netip.AddrPort]bool)
		d.tuples = make(map[[2]netip.AddrPort]bool)
	}
	pair := [2]netip.AddrPort{local, remote}
	l, t := d.locals[local], d.tuples[pair]
	r.LocalReused, r.TupleReused = &l, &t
	d.locals[local], d.tuples[pair] = true, true
}

// Only copy documented error fields. Scrub credentials already minted in this
// invocation and credential fields echoed alongside an error. Never retain a
// raw body or include a URL, headers or arbitrary nested objects in the report.
func (p provider) mintError(body io.Reader, record *mintRecord) {
	var obj map[string]any
	dec := json.NewDecoder(io.LimitReader(body, 64<<10))
	dec.UseNumber()
	if dec.Decode(&obj) != nil {
		return
	}
	secrets := []string{p.key, p.token}
	if p.diag != nil {
		secrets = append(secrets, p.diag.secrets...)
	}
	var collect func(any)
	collect = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for k, item := range v {
				switch strings.ToLower(k) {
				case "username", "credential", "password", "token", "realm", "nonce":
					if s, ok := item.(string); ok && s != "" {
						secrets = append(secrets, s)
					}
				}
				collect(item)
			}
		case []any:
			for _, item := range v {
				collect(item)
			}
		}
	}
	collect(obj)
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	clean := func(value any) string {
		var s string
		switch v := value.(type) {
		case string:
			s = v
		case json.Number:
			s = string(v)
		}
		for _, secret := range secrets {
			if secret == "" {
				continue
			}
			for _, form := range []string{secret, url.PathEscape(secret), url.QueryEscape(secret)} {
				s = strings.ReplaceAll(s, form, "[redacted]")
			}
		}
		runes := []rune(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, s))
		return string(runes[:min(len(runes), 512)])
	}
	if list, ok := obj["errors"].([]any); ok && len(list) > 0 {
		if first, ok := list[0].(map[string]any); ok {
			obj = first
		}
	} else if nested, ok := obj["error"].(map[string]any); ok {
		obj = nested
	}
	record.ProviderCode, record.ProviderMessage = clean(obj["code"]), clean(obj["message"])
	if record.ProviderCode == "" {
		record.ProviderCode = clean(obj["errorCode"])
	}
	if record.ProviderMessage == "" {
		record.ProviderMessage = clean(obj["errorDescription"])
	}
	if record.ProviderMessage == "" {
		record.ProviderMessage = clean(obj["error"])
	}
}
