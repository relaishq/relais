package supportbundle

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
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
var secretName = `[a-z0-9_.-]*(?:password|passwd|secret|token|credential|turn[_-]?username|signature|authorization|api[_-]?key|apikey|access[_-]?key|private[_-]?key|sessionstore[_-]?(?:old[_-]?)?keys?)[a-z0-9_.-]*`

var (
	secretNamePattern = regexp.MustCompile(`(?i)^` + secretName + `$`)
	// NAME=value, NAME: value, "name":"value", name='value' and the same
	// inside JSON-escaped text (\"name\":\"value\"). Quoted values may hold
	// escaped quotes. An "Authorization: Bearer x" value takes its scheme
	// word along. An unquoted value keeps backslashes, except one that escapes
	// a quote, and stops at a quote or a separator (& , ; }), so the text
	// around it stays valid.
	assignment = regexp.MustCompile(`(?i)(` + secretName + `)(\\?["']?[ \t]*[:=][ \t]*)(` +
		`\\"(?:\\\\\\"|[^"\\\r\n]|\\[^"\r\n])*\\"|"(?:[^"\\\r\n]|\\.)*"|'(?:[^'\\\r\n]|\\.)*'|` +
		`(?:bearer|basic)[ \t]+[^\s"',;}&]+|(?:[^\s"',;}&\\]|\\[^"'\s])+)`)
	bearer = regexp.MustCompile(`(?i)(bearer[ \t]+)[a-z0-9._~+/=-]+`)
	// Case-sensitive: lowercase prose such as "basic auth" is left alone,
	// and a capitalized "Basic word" in prose is removed too (accepted).
	basicAuth = regexp.MustCompile(`\b(Basic[ \t]+)[A-Za-z0-9+/]{4,}={0,2}`)
	// scheme://user:password@ and scheme://:password@.
	userinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@:]*:[^/\s@]+@`)
	// A presigned URL carries its credential in the query string.
	amzQuery  = regexp.MustCompile(`(?i)\?[^\s"'<>]*x-amz-[^\s"'<>]*`)
	keyMarker = regexp.MustCompile(`-----(?:BEGIN|END) [A-Z0-9 ]*PRIVATE KEY-----`)
	// A key body line, a line a known value already replaced, or a blank line.
	keyLine = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{2,}=*|\[redacted\]|)$`)
)

// redactKeys removes each BEGIN or END ... PRIVATE KEY line together with
// the key lines next to it (base64, already redacted, or blank). That covers
// a whole block, a block without its END line, and one whose BEGIN line was
// cut off by truncation. It runs after the exact values are replaced.
func redactKeys(t string) string {
	if !keyMarker.MatchString(t) {
		return t
	}
	lines := strings.Split(t, "\n")
	key := func(i int) bool { return keyLine.MatchString(strings.TrimSpace(lines[i])) }
	drop := make([]bool, len(lines))
	for i, line := range lines {
		if !keyMarker.MatchString(line) {
			continue
		}
		drop[i] = true
		for j := i - 1; j >= 0 && key(j); j-- {
			drop[j] = true
		}
		for j := i + 1; j < len(lines) && key(j); j++ {
			drop[j] = true
		}
	}
	var out []string
	for i, line := range lines {
		if !drop[i] {
			out = append(out, line)
		} else if i == 0 || !drop[i-1] {
			out = append(out, "[redacted private key]")
		}
	}
	return strings.Join(out, "\n")
}

// scrubber removes known secret values in every common encoding, then
// credential-shaped text. Values are held in memory only.
type scrubber struct{ values []string }

func newScrubber(raw []string) *scrubber {
	seen := map[string]bool{}
	add := func(v string) {
		if len(v) >= 8 {
			seen[v] = true
			// A JSON-encoded log line escapes quotes and backslashes, and
			// & < > too unless HTML escaping is off.
			if data, err := json.Marshal(v); err == nil {
				seen[strings.Trim(string(data), `"`)] = true
			}
			seen[strings.Trim(encodeJSON(v, ""), `"`)] = true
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
	// Exact values first: they are the main guarantee and must see the
	// text before any pattern changes it.
	for _, v := range s.values {
		t = strings.ReplaceAll(t, v, redacted)
	}
	t = redactKeys(t)
	t = amzQuery.ReplaceAllString(t, "?"+redacted)
	t = userinfo.ReplaceAllString(t, "${1}"+redacted+"@")
	// Labeled values first, so a scheme pattern cannot eat a label.
	t = assignment.ReplaceAllStringFunc(t, func(match string) string {
		parts := assignment.FindStringSubmatch(match)
		if parts[3] == omitted {
			return match // already removed by an allowlist
		}
		return parts[1] + parts[2] + redacted
	})
	t = bearer.ReplaceAllString(t, "${1}"+redacted)
	return basicAuth.ReplaceAllString(t, "${1}"+redacted)
}

// scrubStrings scrubs every string field of a decoded value in place, before it is
// encoded again: encoding can escape a secret into a form the text pass misses.
func (s *scrubber) scrubStrings(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			s.scrubStrings(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				s.scrubStrings(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			s.scrubStrings(v.Index(i))
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			if key.Kind() == reflect.String {
				value := v.MapIndex(key)
				v.SetMapIndex(key, reflect.Value{})
				v.SetMapIndex(reflect.ValueOf(s.text(key.String())).Convert(key.Type()), value)
			}
		}
	case reflect.String:
		if v.CanSet() {
			v.SetString(s.text(v.String()))
		}
	}
}

// envValues returns the values of secret-named KEY=VALUE entries.
// RELAIS_SESSIONSTORE_OLD_KEYS is a JSON object of key IDs to encoded keys
// (pkg/sessionstore/key_config.go); each key is registered on its own. The
// grammar is mirrored, not reused, so an entry that the process would refuse
// still counts as a secret here.
func envValues(entries []string) []string {
	var values []string
	for _, entry := range entries {
		name, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || !secretNamePattern.MatchString(name) {
			continue
		}
		value = strings.Trim(value, `"'`)
		values = append(values, value)
		if name == "RELAIS_SESSIONSTORE_OLD_KEYS" {
			var keys map[string]string
			if json.Unmarshal([]byte(value), &keys) == nil {
				for _, key := range keys {
					values = append(values, key)
				}
			}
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

// unitValues lists systemd directives whose values the bundle keeps. Every
// other directive, including Exec*, Environment* and drop-in settings it does
// not know, shows as NAME=[omitted].
var unitValues = map[string]bool{
	"Description": true, "Documentation": true, "After": true, "Before": true, "Wants": true,
	"Requires": true, "BindsTo": true, "PartOf": true, "Conflicts": true, "WantedBy": true,
	"RequiredBy": true, "StartLimitIntervalSec": true, "StartLimitBurst": true, "Type": true,
	"User": true, "Group": true, "Restart": true, "RestartSec": true, "RestartPreventExitStatus": true,
	"TimeoutStartSec": true, "TimeoutStopSec": true, "TimeoutSec": true, "RemainAfterExit": true,
	"KillMode": true, "KillSignal": true, "UMask": true, "NoNewPrivileges": true, "ProtectSystem": true,
	"ProtectHome": true, "PrivateTmp": true, "PrivateDevices": true, "RestrictSUIDSGID": true,
	"LockPersonality": true, "RestrictAddressFamilies": true, "CapabilityBoundingSet": true,
	"AmbientCapabilities": true, "IPAddressDeny": true, "IPAddressAllow": true, "StandardOutput": true,
	"StandardError": true, "LimitNOFILE": true, "MemoryMax": true, "CPUQuota": true,
	"OnCalendar": true, "AccuracySec": true, "Persistent": true, "DynamicUser": true,
	"StateDirectory": true, "StateDirectoryMode": true, "Nice": true,
}

// unitPath is the "# /path" line systemctl cat prints before each file.
var unitPath = regexp.MustCompile(`^# /[^\s]+$`)

// unitName is a plain directive name; anything else is not parsed.
var unitName = regexp.MustCompile(`^[A-Za-z]+$`)

// filterUnit passes systemctl cat output through the directive allowlist.
// A continuation line (after a line ending in a backslash) is omitted whole.
func filterUnit(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	continued := false
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if continued {
			// A continuation ends at a line without a trailing backslash;
			// systemd skips comment lines inside it.
			continued = strings.HasSuffix(line, "\\") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";")
			lines[i] = omitted
			continue
		}
		continued = strings.HasSuffix(line, "\\")
		name, value, assigned := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		switch {
		case line == "" || unitPath.MatchString(line):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && !assigned:
		case !assigned || !unitName.MatchString(name):
			line = omitted
		case unitValues[name]:
		case name == "LoadCredential":
			id, _, _ := strings.Cut(value, ":")
			line = name + "=" + strings.TrimSpace(id)
		default:
			line = name + "=" + omitted
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

// Flags whose values the bundle keeps, and flags that take no value. Every
// other flag is treated as taking a value, as Go's flag package does.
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
		"idle-managed": true, "frame-cache-off": true, "srtp-diagnostics": true, "version": true,
	}
)

// IsBoolFlag reports whether the bundle parses a flag as taking no value.
// Each Relais program's tests check that all of its boolean flags are listed:
// a missing one would make the next argument look like its value and print
// the argument after it, which may be a secret, as a flag name.
func IsBoolFlag(name string) bool { return flagBools[name] }

// redactArgv keeps the program name, every flag name and only allowlisted
// flag values. It parses like Go's flag package: a flag that takes a value
// consumes the next argument whatever it starts with, and "--" or the first
// non-flag argument ends the flags. Positional arguments are omitted.
func redactArgv(args []string) string {
	if len(args) == 0 {
		return ""
	}
	out := []string{filepath.Base(args[0])}
	positional := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		trimmed := strings.TrimLeft(arg, "-")
		if positional || len(arg) < 2 || arg[0] != '-' || trimmed == "" || len(arg)-len(trimmed) > 2 {
			if arg == "--" && !positional {
				out = append(out, arg)
			} else {
				out = append(out, omitted)
			}
			positional = true
			continue
		}
		dashes := arg[:len(arg)-len(trimmed)]
		name, value, hasValue := strings.Cut(trimmed, "=")
		if !hasValue && !flagBools[name] && i+1 < len(args) {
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
