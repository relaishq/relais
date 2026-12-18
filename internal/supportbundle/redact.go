package supportbundle

import (
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	redacted = "[redacted]"
	omitted  = "[omitted]" // a value outside an allowlist
)

// secretName matches a setting, flag, header or JSON field that holds a
// secret. It is deliberately broad: removing a harmless value costs little.
var secretName = `[a-z0-9_.-]*(?:password|passwd|secret|token|credential|authorization|api[_-]?key|apikey|access[_-]?key|private[_-]?key|sessionstore[_-]?(?:old[_-]?)?keys?)[a-z0-9_.-]*`

var (
	secretNamePattern = regexp.MustCompile(`(?i)^` + secretName + `$`)
	// NAME=value, NAME: value, "name":"value" and name='value'.
	assignment = regexp.MustCompile(`(?i)(` + secretName + `)("?[ \t]*[:=][ \t]*)("[^"\r\n]*"|'[^'\r\n]*'|[^\s"',;}&]+)`)
	bearer     = regexp.MustCompile(`(?i)(bearer[ \t]+)[a-z0-9._~+/=-]+`)
	userinfo   = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@:]+:[^/\s@]+@`)
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
)

// scrubber removes known secret values in every common encoding, then
// credential-shaped text. Values are held in memory only.
type scrubber struct{ values []string }

func newScrubber(raw []string) *scrubber {
	seen := map[string]bool{}
	add := func(v string) {
		if len(v) >= 8 {
			seen[v] = true
		}
	}
	for _, v := range raw {
		v = strings.TrimSpace(v)
		if len(v) < 8 {
			continue // too short to remove without damaging ordinary text
		}
		add(v)
		// A session-store key may be configured as hex or base64; a log
		// could show either encoding of the same bytes.
		var decoded []byte
		if b, err := hex.DecodeString(v); err == nil {
			decoded = b
		} else if b, err := base64.StdEncoding.DecodeString(v); err == nil {
			decoded = b
		} else if b, err := base64.URLEncoding.DecodeString(v); err == nil {
			decoded = b
		}
		if len(decoded) >= 8 {
			add(hex.EncodeToString(decoded))
			add(strings.ToUpper(hex.EncodeToString(decoded)))
			add(base64.StdEncoding.EncodeToString(decoded))
			add(base64.RawStdEncoding.EncodeToString(decoded))
			add(base64.URLEncoding.EncodeToString(decoded))
			add(base64.RawURLEncoding.EncodeToString(decoded))
		}
	}
	s := &scrubber{}
	for v := range seen {
		s.values = append(s.values, v)
	}
	// Longest first, so a value that contains another is removed whole.
	slices.SortFunc(s.values, func(a, b string) int { return len(b) - len(a) })
	return s
}

func (s *scrubber) text(t string) string {
	for _, v := range s.values {
		t = strings.ReplaceAll(t, v, redacted)
	}
	t = privateKey.ReplaceAllString(t, "[redacted private key]")
	t = bearer.ReplaceAllString(t, "${1}"+redacted)
	t = userinfo.ReplaceAllString(t, "${1}"+redacted+"@")
	return assignment.ReplaceAllStringFunc(t, func(match string) string {
		parts := assignment.FindStringSubmatch(match)
		if parts[3] == omitted {
			return match // already removed by an allowlist
		}
		return parts[1] + parts[2] + redacted
	})
}

// envValues returns the values of secret-named KEY=VALUE entries.
func envValues(entries []string) []string {
	var values []string
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if ok && secretNamePattern.MatchString(name) {
			values = append(values, strings.Trim(value, `"'`))
		}
	}
	return values
}

// settingValues is the allowlist of deployment settings whose values the
// bundle keeps. Any other key is listed with its value omitted.
var settingValues = map[string]bool{
	"RELAIS_REDIS_ADDR": true, "RELAIS_REDIS_CLUSTER": true, "RELAIS_REDIS_TLS": true,
	"RELAIS_REDIS_PREFIX": true, "RELAIS_REDIS_TLS_SERVER_NAME": true, "RELAIS_REDIS_TLS_CA_FILE": true,
	"RELAIS_REDIS_ALLOW_LOCAL_6379": true, "RELAIS_PRIVATE_NETS": true, "RELAIS_FAILURE_REPORT_OFF_FILE": true,
	"RELAIS_BIN_DIR": true, "RELAY_PRIVATE": true, "RELAY_PUBLIC": true, "RELAY_TWO_PRIVATE": true,
	"RELAY_SLOT": true, "CONTROL_PRIVATE": true, "WORKER_CALL_CAP": true, "NODE_PRIVATE": true,
	"WORKER_NAME": true, "WORKER_AGENT": true, "RELAY_MEDIA_PORT": true, "RELAY_LEG_PORT": true,
	"RELAY_HTTP_PORT": true, "RELAY_TWO_HTTP_PORT": true, "WORKER_MEDIA_PORT": true,
	"WORKER_HTTP_PORT": true, "CONTROL_HTTP_PORT": true, "SIGNAL_PORT": true,
	// The local topology's state/config written by start.sh.
	"bin": true, "redis_port": true, "port_base": true, "agent": true, "worker_bin": true,
}

// setting renders one KEY=VALUE through the allowlist.
func setting(name, value string) string {
	switch {
	case name == "RELAIS_FAILURE_REPORT":
		return name + "=" + reportMode(value)
	case settingValues[name]:
		return name + "=" + value
	default:
		return name + "=" + omitted
	}
}

// reportMode keeps the failure-report mode, never an endpoint address.
func reportMode(value string) string {
	if value == "log" || value == "off" || value == "" {
		return value
	}
	return "endpoint"
}

// Flags whose values the bundle keeps, and flags that take no value.
var (
	flagValues = map[string]bool{
		"http": true, "media": true, "leg": true, "advertise-media": true, "relay-lease": true,
		"relay-slot": true, "name": true, "relay-leg": true, "relay-media": true, "control": true,
		"agent": true, "worker": true, "relay": true, "worker-call-cap": true, "listen": true,
		"advertise-ips": true, "cert-out": true, "cert": true, "redis": true, "redis-prefix": true,
		"hold-timeout": true, "drain-timeout": true, "store-outage-budget": true,
		"failure-report-off-file": true, "generation": true, "idle-quiet-interval": true,
		"host-id": true, "cold-carrier-worker": true, "cold-carrier-provider": true,
		"cold-carrier-server": true, "worker-retirement-grace": true, "max-flows": true,
		"bind": true, "port": true, "dir": true, "appendonly": true, "save": true,
	}
	flagBools = map[string]bool{
		"standby": true, "worker-registration": true, "redis-cluster": true, "demo-register": true,
		"clock-prober": true, "scale-to-zero-store": true, "durable-store": true,
		"agent-split-checkpoints": true, "buffer-off": true, "route-restore-off": true,
		"idle-managed": true, "cache-off": true,
	}
)

// redactArgv keeps the program name, every flag name and only allowlisted
// flag values. Positional arguments and other values are omitted.
func redactArgv(args []string) string {
	if len(args) == 0 {
		return ""
	}
	out := []string{filepath.Base(args[0])}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		trimmed := strings.TrimLeft(arg, "-")
		if trimmed == arg || trimmed == "" {
			out = append(out, omitted)
			continue
		}
		dashes := arg[:len(arg)-len(trimmed)]
		name, value, hasValue := strings.Cut(trimmed, "=")
		if !hasValue && !flagBools[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			value, hasValue = args[i+1], true
			i++
		}
		switch {
		case !hasValue:
			out = append(out, dashes+name)
		case flagBools[name] && (value == "true" || value == "false"):
			out = append(out, dashes+name+"="+value)
		case name == "failure-report":
			out = append(out, dashes+name+"="+reportMode(value))
		case flagValues[name]:
			out = append(out, dashes+name+"="+value)
		default:
			out = append(out, dashes+name+"="+omitted)
		}
	}
	return strings.Join(out, " ")
}
