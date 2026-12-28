package supportbundle

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var bundleNow = time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)

// fakeRunner answers external commands from a table keyed by the joined
// command line; a key ending in "*" matches a prefix, the longest first.
func fakeRunner(t *testing.T, answers map[string]string) func(context.Context, string, ...string) ([]byte, error) {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		if strings.HasSuffix(line, " -version") {
			return []byte(filepath.Base(name) + " version=0.6.0 commit=abc1234 date=2026-12-18\n"), nil
		}
		if out, ok := answers[line]; ok {
			return []byte(out), nil
		}
		best, found := "", false
		for key := range answers {
			if prefix, ok := strings.CutSuffix(key, "*"); ok && strings.HasPrefix(line, prefix) && len(key) > len(best) {
				best, found = key, true
			}
		}
		if found {
			return []byte(answers[best]), nil
		}
		return nil, errors.New("exit status 1")
	}
}

// streamFrom serves streamed reads from the same table as fakeRunner.
func streamFrom(run func(context.Context, string, ...string) ([]byte, error)) func(context.Context, string, ...string) (io.ReadCloser, error) {
	return func(ctx context.Context, name string, args ...string) (io.ReadCloser, error) {
		out, err := run(ctx, name, args...)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(out)), nil
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
}

func failureLine(class string, at time.Time) string {
	return fmt.Sprintf(`2026/12/18 09:00:00 failure-report {"schema":1,"version":"0.6.0","commit":"abc1234","class":%q,"at":%q,"dropped":0}`,
		class, at.Format(time.RFC3339))
}

// fakeControl serves /status with a canary in error text and in a field
// outside the allowlist, and /metrics with a canary in another metric.
func fakeControl(t *testing.T, statusSecret, outside string) *httptest.Server {
	encoded, err := json.Marshal(statusSecret)
	require.NoError(t, err)
	statusSecret = strings.Trim(string(encoded), `"`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			_, _ = fmt.Fprintf(w, `{"ready":true,"lost_count":0,"workers":[{"name":"w1","address":"127.0.0.1:25701","call_count":1}],
"relays":[{"name":"r1","error":"relay refused %s"}],"calls":[{"id":"call-1","owner":"w1"}],"takeovers":[],
"unknown_field":%q,"session_store_keys":{"state":"ok"},
"store_requirements":{"level":"unverified","eviction":{"state":"met","detail":"fine"},"durability":{"state":"unverified","detail":"refused password=%s"}},"rebuild":{"phase":"ready","error":"store said password=%s"},
"pool":{"stale":false,"age_seconds":1}}`, statusSecret, outside, outside, outside)
		case "/metrics":
			_, _ = fmt.Fprintf(w, "# HELP relais_control_takeovers_total Takeovers.\nrelais_control_takeovers_total 1\n"+
				"relais_store_commands_total{result=\"ok\"} 5\nother_metric{label=%q} 1\n", outside)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func requireSections(t *testing.T, text string) {
	t.Helper()
	for _, name := range Sections {
		require.Contains(t, text, "=== relais-support-bundle schema=1 section="+name+" ", "section %s", name)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "=== ") {
			for _, tag := range []string{"schema=", "section=", "component=", "source=", "redaction=", "truncated="} {
				require.Contains(t, line, tag, line)
			}
		}
	}
	require.Contains(t, text, `"kept": "addresses, hostnames, worker names, call IDs and error text"`)
	require.Contains(t, text, "durability/eviction: NOT-CHECKED")
}

// sectionText returns the first section with this name, without its header.
func sectionText(text, name string) string {
	_, rest, _ := strings.Cut(text, " section="+name+" ")
	body, _, _ := strings.Cut(rest, "\n=== ")
	return body
}

func requireNoCanary(t *testing.T, text string, canaries map[string]string) {
	t.Helper()
	for form, canary := range canaries {
		require.NotContains(t, text, canary, "%s leaked into the bundle", form)
	}
}

func TestLocalBundleRemovesSeededSecrets(t *testing.T) {
	key := []byte("support-bundle-session-key-32byt")
	hexKey := hex.EncodeToString(key)
	credential := "workercredentialCANARY0123456789abcdef"
	token := "signaltokenCANARY0123456789abcdefghijk"
	canaries := map[string]string{
		"session key hex":           hexKey,
		"session key upper hex":     strings.ToUpper(hexKey),
		"session key base64":        base64.StdEncoding.EncodeToString(key),
		"worker credential raw":     credential,
		"signal token raw":          token,
		"assignment":                "assignmentCANARY77",
		"bearer":                    "bearerCANARY.abc_def",
		"json field":                "jsonCANARY-value",
		"url password":              "urlpasswordCANARY",
		"private key":               "pemCANARYbody",
		"argv bridge token":         "bridgeCANARYspace",
		"argv bridge token equals":  "bridgeCANARYequals",
		"argv unknown flag":         "customflagCANARY",
		"failure endpoint":          "collector.CANARY.example",
		"environment api key":       "sk-environmentCANARY0123",
		"status field outside view": "outsideCANARY",
		"status secret with &":      `amp&"CANARYquote\\x`,
		"truncated private key":     "tailpemCANARY",
	}
	root := t.TempDir()
	state := filepath.Join(root, "state")
	bin := filepath.Join(root, "bin")
	for _, name := range []string{"relais-relay", "relais-worker", "relais-control", "relais-signal"} {
		writeFile(t, filepath.Join(bin, name), "#!/bin/sh\n", 0o755)
	}
	writeFile(t, filepath.Join(state, "config"), fmt.Sprintf("bin=%s\nredis_port=16480\nport_base=25700\nagent=echo\nworker_bin=%s\n", bin, filepath.Join(bin, "relais-worker")), 0o600)
	writeFile(t, filepath.Join(state, "secrets/sessionstore.key"), hexKey+"\n", 0o600)
	writeFile(t, filepath.Join(state, "secrets/worker.credential"), credential+"\n", 0o600)
	writeFile(t, filepath.Join(state, "secrets/signal.token"), token+"\n", 0o600)
	writeFile(t, filepath.Join(state, "pids"), "control|101|Fri Dec 18 09:00:00 2026|relais-control\n"+
		"worker-1|102|Fri Dec 18 09:00:01 2026|relais-worker\nworker-2|103|Fri Dec 18 09:00:02 2026|relais-worker\n", 0o600)
	offFile := "/etc/relais-test-off"
	writeFile(t, filepath.Join(root, offFile), "", 0o600)
	control := strings.Join([]string{
		"2026/12/18 08:00:00 failure reporting on: one failure-report log line per failure class (versions, class, timing only); create /etc/relais-failure-report-off to stop it without a restart",
		"RELAIS_REDIS_PASSWORD=" + canaries["assignment"],
		"GET /calls Authorization: Bearer " + canaries["bearer"],
		`provider reply {"api_key":"` + canaries["json field"] + `","ok":true}`,
		"store startup failed: WRONGPASS " + credential + " rejected",
		"snapshot key " + canaries["session key base64"] + " and " + canaries["session key upper hex"],
		"dial redis://relais:" + canaries["url password"] + "@cache.example.invalid:6379",
		"-----BEGIN RSA PRIVATE KEY-----\n" + canaries["private key"] + "\n-----END RSA PRIVATE KEY-----",
		// Free text: only the exact secret values can remove these.
		"keep-1 agent reply echoed " + canaries["environment api key"] + " back keep-2",
		"keep-3 credential " + credential + " keep-4",
		"keep-5 token " + token + " keep-6",
		"keep-7 old snapshot " + canaries["session key base64"] + " keep-8",
		failureLine("worker_declared_dead", bundleNow.Add(-48*time.Hour)),
		failureLine("takeover_completed", bundleNow.Add(-time.Hour)),
		failureLine("control_store_unavailable", bundleNow.Add(-30*time.Minute)),
	}, "\n")
	writeFile(t, filepath.Join(state, "logs/control.log"), control+"\n", 0o600)
	var worker strings.Builder
	for i := range 6000 {
		fmt.Fprintf(&worker, "worker line %d\n", i)
	}
	worker.WriteString("agent failed with " + token + "\n")
	worker.WriteString(strings.Repeat("A", 64) + "\n" + canaries["truncated private key"] + strings.Repeat("B", 60) + "\n-----END PRIVATE KEY-----\nkeep-9 after key\n")
	writeFile(t, filepath.Join(state, "logs/worker-1.log"), worker.String(), 0o600)
	server := fakeControl(t, canaries["status secret with &"], canaries["status field outside view"])
	run := fakeRunner(t, map[string]string{
		"ps -p 101 -o lstart=":   "Fri Dec 18 09:00:00 2026\n",
		"ps -ww -p 101 -o args=": "/x/relais-control -http 127.0.0.1:25710 -failure-report https://" + canaries["failure endpoint"] + "/r -failure-report-off-file " + offFile + " -worker-registration\n",
		"ps -p 102 -o lstart=":   "Fri Dec 18 09:00:01 2026\n",
		"ps -ww -p 102 -o args=": "/x/relais-worker -name w1 -bridge-dev-token " + canaries["argv bridge token"] + " -bridge-dev-token=" + canaries["argv bridge token equals"] + " -custom " + canaries["argv unknown flag"] + " -agent echo\n",
		"ps -p 103 -o lstart=":   "Fri Dec 18 10:00:00 2026\n",
		"ps -ww -p 103 -o args=": "/x/other " + canaries["argv unknown flag"] + "\n",
	})
	output := filepath.Join(root, "bundle.txt")
	config := Config{Role: "control", State: state, Control: server.URL, Since: 24 * time.Hour, Output: output, Root: root,
		Now: func() time.Time { return bundleNow }, Run: run, Client: server.Client(),
		Environ: func() []string {
			return []string{"OPENAI_API_KEY=" + canaries["environment api key"], "RELAIS_SIGNAL_TOKEN=" + canaries["status secret with &"], "PATH=/usr/bin"}
		}}
	path, err := Write(context.Background(), config)
	require.NoError(t, err)
	require.Equal(t, output, path)
	info, err := os.Stat(output)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	text := string(data)
	requireNoCanary(t, text, canaries)
	requireSections(t, text)
	require.Contains(t, text, "section=log component=worker-1 source=file redaction=scrubbed truncated=true")
	require.Contains(t, text, "section=log component=control source=file redaction=scrubbed truncated=false")
	require.Contains(t, text, "worker line 5999")
	require.NotContains(t, text, "worker line 999\n", "older lines beyond the cap are dropped")
	failures := sectionText(text, "failures")
	require.Contains(t, failures, `"class":"takeover_completed"`)
	require.NotContains(t, failures, `"class":"worker_declared_dead"`, "events before -since are left out")
	require.Contains(t, text, "control_store_unavailable=1 last=2026-12-18T09:00:00Z incomplete (off file exists=true now)")
	require.Contains(t, text, "reporter: mode=log state=on (latest control startup line) off_file="+offFile+" off_file_exists=true")
	require.Contains(t, text, "relais_control_takeovers_total 1")
	require.Contains(t, text, `relais_store_commands_total{result="ok"} 5`)
	require.NotContains(t, text, "other_metric")
	require.Contains(t, sectionText(text, "store"), "store_requirements.level=unverified")
	require.Contains(t, sectionText(text, "store"), `store_requirements.durability=unverified detail="refused password=[redacted]"`)
	require.Contains(t, text, "-failure-report=endpoint")
	require.Contains(t, text, "-bridge-dev-token=[omitted] -bridge-dev-token=[omitted] -custom=[omitted] -agent=echo")
	require.Contains(t, text, "worker-2 pid=103: process identity changed; arguments not read")
	require.Contains(t, text, `"owner_address"`, "addresses stay in the status view")
	require.Contains(t, text, "127.0.0.1:25701")
	require.Contains(t, text, "relais-control version=0.6.0 commit=abc1234")
	for _, kept := range []string{"keep-1 agent reply echoed [redacted] back keep-2", "keep-3 credential [redacted] keep-4",
		"keep-5 token [redacted] keep-6", "keep-7 old snapshot [redacted] keep-8", "[redacted private key]\nkeep-9 after key",
		`"error": "relay refused [redacted]"`} {
		require.Contains(t, text, kept)
	}
	require.Contains(t, failures, "2 in the window, incomplete (off file exists=true now); newest 2 listed")

	_, err = Write(context.Background(), config)
	require.ErrorIs(t, err, os.ErrExist, "an existing bundle is never overwritten")
}

func TestSystemdBundleRemovesSeededSecrets(t *testing.T) {
	key := []byte("systemd-bundle-session-key-32byt")
	password := "storepasswordCANARY0123456789abcdefghi"
	credential := "registrationCANARY0123456789abcdefghij"
	token := "signalsystemdCANARY0123456789abcdefghij"
	oldHex := []byte("old-session-key-one-32-bytes-abc")
	oldB64 := []byte("old-session-key-two-32-bytes-xyz")
	canaries := map[string]string{
		"old key hex form":           hex.EncodeToString(oldHex),
		"old key hex as base64":      base64.StdEncoding.EncodeToString(oldHex),
		"old key base64 form":        base64.StdEncoding.EncodeToString(oldB64),
		"environment cf token":       "cfturnCANARY0123",
		"extra runtime env file":     "agentenvCANARY01",
		"extra runtime plain file":   "agentplainCANARY",
		"store password raw":         password,
		"worker credential raw":      credential,
		"signal token raw":           token,
		"session key base64":         base64.StdEncoding.EncodeToString(key),
		"session key hex":            hex.EncodeToString(key),
		"unit environment password":  "unitpasswordCANARY",
		"node.env unknown setting":   "customsettingCANARY",
		"node.env secret-named":      "extratokenCANARY",
		"node.json secret ARN":       "secretarnCANARY",
		"node.json worker URL":       "workerurlCANARY",
		"node.json owner secret ARN": "ownersecretarnCANARY",
		"worker.env model key":       "modelkeyCANARY01",
		"worker.env TURN username":   "turnuserCANARY01",
		"worker.env TURN credential": "turncredCANARY01",
		"argv bridge token":          "procbridgeCANARY",
		"status field outside view":  "systemdoutsideCANARY",
		"failure endpoint in node":   "endpointCANARY.example",
		"failure endpoint in unit":   "unitendpointCANARY.example",
		"journal bearer":             "journalbearerCANARY",
		"journal json secret":        "journaljsonCANARY",
		"environment turn secret":    "turnsecretCANARY0",
		"control journal assignment": "controlassignCANARY",
	}
	root := t.TempDir()
	server := fakeControl(t, credential, canaries["status field outside view"])
	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), strings.Join([]string{
		"RELAIS_REDIS_ADDR=clustercfg.example.invalid:6379", "RELAIS_REDIS_CLUSTER=1", "RELAIS_REDIS_TLS=1",
		"RELAIS_REDIS_PREFIX=relais:preview:", "CONTROL_PRIVATE=" + host, "CONTROL_HTTP_PORT=" + port,
		"RELAIS_FAILURE_REPORT=https://" + canaries["failure endpoint in node"] + "/r",
		"CUSTOM_SETTING=" + canaries["node.env unknown setting"], "EXTRA_TOKEN=" + canaries["node.env secret-named"],
	}, "\n")+"\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/relais/node.json"), `{"region":"us-west-2","version":"0.6.0","architecture":"arm64","sha256":"`+
		strings.Repeat("a", 64)+`","ssm":"true","components":["control","signal"],"secrets":{"control":"arn:aws:secretsmanager:us-west-2:1:secret:`+
		canaries["node.json secret ARN"]+`"},"workerSecret":"arn:aws:secretsmanager:us-west-2:1:secret:`+canaries["node.json owner secret ARN"]+`","workerURL":"https://example.invalid/`+canaries["node.json worker URL"]+`"}`, 0o600)
	writeFile(t, filepath.Join(root, "run/relais/control.env"), "RELAIS_REDIS_USERNAME=control\nRELAIS_REDIS_PASSWORD="+password+
		"\nRELAIS_WORKER_CREDENTIAL="+credential+"\nRELAIS_SESSIONSTORE_KEY="+canaries["session key base64"]+
		"\nRELAIS_SESSIONSTORE_OLD_KEYS="+fmt.Sprintf(`{"1":%q,"2":%q}`, canaries["old key hex form"], canaries["old key base64 form"])+"\n", 0o600)
	writeFile(t, filepath.Join(root, "run/relais/signal.token"), token, 0o600)
	// prepare.py adds the owner's model settings to the worker's own values.
	writeFile(t, filepath.Join(root, "run/relais/worker.env"), "RELAIS_REDIS_USERNAME=worker\nRELAIS_MODEL_API_KEY="+canaries["worker.env model key"]+
		"\nRELAIS_MODEL_TURN_USERNAME="+canaries["worker.env TURN username"]+"\nRELAIS_MODEL_TURN_CREDENTIAL="+canaries["worker.env TURN credential"]+"\n", 0o600)
	// Files a custom unit adds next to prepare.py's are secret sources too.
	writeFile(t, filepath.Join(root, "run/relais/agent.env"), "OPENAI_API_KEY="+canaries["extra runtime env file"]+"\n", 0o600)
	writeFile(t, filepath.Join(root, "run/relais/agent.secret"), canaries["extra runtime plain file"]+"\n", 0o600)
	writeFile(t, filepath.Join(root, "proc/4242/cmdline"), strings.Join([]string{"/opt/relais/bin/relais-control", "-http", host + ":" + port,
		"-bridge-dev-token", canaries["argv bridge token"], "-worker-registration", ""}, "\x00"), 0o644)
	writeFile(t, filepath.Join(root, "opt/relais/bin/relais-control"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(root, "opt/relais/bin/compatibility.json"), `{"manifest_version":1,"version":"0.6.0","commit":"abc1234"}`, 0o644)
	unitText := "# /etc/systemd/system/relais-control.service\n[Unit]\nDescription=Relais control\nAfter=relais-prepare.service\n[Service]\n" +
		"EnvironmentFile=/run/relais/control.env\nUser=relais\nRestart=on-failure\nLoadCredential=store-ca:/etc/relais/ca.pem\n" +
		"Environment=\"RELAIS_REDIS_PASSWORD=" + canaries["unit environment password"] + " x\" RELAIS_REDIS_TLS=1 RELAIS_FAILURE_REPORT=https://" +
		canaries["failure endpoint in unit"] + "/r\nExecStart=/opt/relais/boot/run.sh control\n  continued " + canaries["unit environment password"] + "\n"
	since := "@" + fmt.Sprint(bundleNow.Add(-24*time.Hour).Unix())
	journal := fmt.Sprintf("%d.000000 host relais-control[4242]: ", bundleNow.Add(-3*time.Hour).Unix())
	run := fakeRunner(t, map[string]string{
		"systemctl cat --no-pager *": unitText,
		"systemctl show relais-control.service *": "ActiveState=active\nSubState=running\nNRestarts=0\nExecMainStatus=0\n" +
			"ExecMainStartTimestamp=Fri 2026-12-18 08:00:00 UTC\nMainPID=4242\n",
		"systemctl show *": "ActiveState=active\nSubState=running\nMainPID=0\n",
		// Endpoint reporting at the window start, then a restart with log reporting.
		"journalctl --no-pager -o short-unix -u relais-control.service --since " + since: strings.Join([]string{
			journal + "failure reporting on: one failure-report log line per failure class (versions, class, timing only); create /etc/relais-failure-report-off to stop it without a restart",
			journal + "store startup retry store=control reason=\"WRONGPASS " + password + "\"",
			journal + "RELAIS_SESSIONSTORE_KEY=" + canaries["control journal assignment"],
			journal + failureLine("control_store_recovered", bundleNow.Add(-2*time.Hour)),
		}, "\n"),
		"journalctl --no-pager -o short-unix -r -u relais-control.service --until @" + fmt.Sprint(bundleNow.Add(-24*time.Hour).Unix()+1): "1766050000.000000 host relais-control[1]: " +
			"failure reporting on: sent to the -failure-report endpoint (versions, class, timing only)\nolder line\n",
		"journalctl --no-pager -o short-iso-precise -u relais-control.service *": "2026-12-18T09:00:00+00:00 host relais-control[4242]: key " +
			hex.EncodeToString(key) + " registration " + credential + "\nRELAIS_SESSIONSTORE_KEY=" + canaries["control journal assignment"] + "\n" +
			// Free text: only the exact secret values can remove these.
			"keep-1 store refused " + password + " keep-2\nkeep-3 decrypt with " + canaries["old key hex as base64"] + " keep-4\n" +
			"keep-5 old " + canaries["old key base64 form"] + " keep-6\nkeep-7 turn " + canaries["environment turn secret"] +
			" cf " + canaries["environment cf token"] + " keep-8\n",
		"journalctl --no-pager -o short-iso-precise -u relais-signal.service *": "2026-12-18T09:00:00+00:00 host relais-signal[1]: Authorization: Bearer " +
			canaries["journal bearer"] + " token " + token + " reply {\"secret\": \"" + canaries["journal json secret"] + "\"}\nkeep-9 signal " + token + " keep-10\n" +
			"keep-11 agent " + canaries["extra runtime env file"] + " and " + canaries["extra runtime plain file"] + " keep-12\n" +
			"keep-13 model " + canaries["worker.env model key"] + " " + canaries["worker.env TURN username"] + " " + canaries["worker.env TURN credential"] + " keep-14\n",
		"journalctl --no-pager -o short-iso-precise -u relais-prepare.service *": "2026-12-18T08:00:00+00:00 host python3[1]: role secrets prepared\n",
	})
	output := filepath.Join(root, "bundle.txt")
	_, err = Write(context.Background(), Config{Role: "control", Since: 24 * time.Hour, Output: output, Root: root,
		Now: func() time.Time { return bundleNow }, Run: run, Stream: streamFrom(run), Client: server.Client(),
		Environ: func() []string {
			return []string{"RELAIS_TURN_SHARED_SECRET=" + canaries["environment turn secret"], "CF_TURN_API_TOKEN=" + canaries["environment cf token"]}
		}})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	text := string(data)
	requireNoCanary(t, text, canaries)
	requireSections(t, text)
	for _, component := range []string{"prepare", "control", "signal"} {
		require.Contains(t, text, "section=log component="+component+" source=journald redaction=scrubbed")
		require.Contains(t, text, "section=config component="+component+" source=systemd redaction=allowlist")
	}
	require.Contains(t, text, "role secrets prepared")
	require.Contains(t, text, "CUSTOM_SETTING=[omitted]")
	require.Contains(t, text, "RELAIS_FAILURE_REPORT=endpoint")
	for _, kept := range []string{"Description=Relais control", "After=relais-prepare.service", "User=relais", "Restart=on-failure",
		"LoadCredential=", "EnvironmentFile=[omitted]", "Environment=[omitted]", "ExecStart=[omitted]\n[omitted]",
		"keep-1 store refused [redacted] keep-2", "keep-3 decrypt with [redacted] keep-4", "keep-5 old [redacted] keep-6",
		"keep-7 turn [redacted] cf [redacted] keep-8", "keep-9 signal [redacted] keep-10", "keep-11 agent [redacted] and [redacted] keep-12",
		"keep-13 model [redacted] [redacted] [redacted] keep-14"} {
		require.Contains(t, text, kept)
	}
	require.Contains(t, text, `version="0.6.0"`)
	require.NotContains(t, text, "us-west-2:1:secret")
	require.NotContains(t, text, "/etc/relais/ca.pem", "LoadCredential keeps only the credential name")
	require.Contains(t, text, "relais-control.service argv: relais-control -http="+host+":"+port+" -bridge-dev-token=[omitted] -worker-registration")
	require.Contains(t, text, "reporter: mode=log state=on")
	require.Contains(t, text, "control_store_recovered=1 last=2026-12-18T07:30:00Z incomplete (control ran with reporting mode=endpoint state=on during the window)",
		"the setting in effect at the window start counts")
	require.Contains(t, text, "control_store_recovered=1")
	require.Contains(t, text, "RELAIS_REDIS_ADDR=clustercfg.example.invalid:6379")
	require.Contains(t, text, "compatibility.json version=0.6.0 commit=abc1234")
	requireNoAlertProbe(t, text) // a control host with alarms off
}

func TestSystemdBundleNeedsReadableSecretDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), "RELAIS_REDIS_TLS=1\n", 0o644)
	writeFile(t, filepath.Join(root, "run/relais/relay.env"), "RELAIS_REDIS_PASSWORD=x\n", 0o600)
	require.NoError(t, os.Chmod(filepath.Join(root, "run/relais"), 0))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "run/relais"), 0o700) })
	_, err := Write(context.Background(), Config{Role: "relay", Since: time.Hour, Output: filepath.Join(root, "b.txt"), Root: root,
		Run: fakeRunner(t, nil), Environ: func() []string { return nil }})
	require.ErrorContains(t, err, "run with sudo")
	_, err = os.Stat(filepath.Join(root, "b.txt"))
	require.ErrorIs(t, err, os.ErrNotExist, "no bundle is written without its secret values")
}

func TestRelayHostBundleNamesWhereControlEvidenceLives(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), "RELAIS_REDIS_TLS=1\nCONTROL_PRIVATE=10.42.10.20\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/relais/node.json"), `{"components":["relay"]}`, 0o600)
	writeFile(t, filepath.Join(root, "run/relais/relay.env"), "RELAIS_REDIS_USERNAME=relay\nRELAIS_REDIS_PASSWORD=relaypassword123\n", 0o600)
	output := filepath.Join(root, "relay.txt")
	run := fakeRunner(t, map[string]string{"systemctl show *": "MainPID=0\n"})
	_, err := Write(context.Background(), Config{Role: "relay", Since: time.Hour, Output: output, Root: root,
		Now: func() time.Time { return bundleNow }, Run: run, Stream: streamFrom(run), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	text := string(data)
	requireSections(t, text)
	require.Contains(t, text, "section=log component=relay-standby source=journald")
	require.Contains(t, text, "not collected: control does not run on this host")
	require.Contains(t, text, "control_store_unavailable=unavailable (not collected: control does not run on this host)")
	require.NotContains(t, text, "control_store_unavailable=0")
	requireNoAlertProbe(t, text)
}

// requireNoAlertProbe checks a host without the alert probe's units: the
// bundle says so in each section and shows no systemd error.
func requireNoAlertProbe(t *testing.T, text string) {
	t.Helper()
	for _, name := range []string{"alerts-timer", "alerts"} {
		require.Contains(t, text, "section=config component="+name+" source=systemd redaction=allowlist truncated=false\nnot installed on this host")
		require.Contains(t, text, "section=log component="+name+" source=journald redaction=scrubbed truncated=false\nnot installed on this host")
	}
	require.Contains(t, text, "\nrelais-alerts.timer: not installed on this host")
	require.Contains(t, text, "\nrelais-alerts.service: not installed on this host")
}

// AlertSignalMissingAlarm says that the probe stopped. The bundle names which
// cause it was: a stopped timer, or a probe whose publication is refused.
func TestControlBundleShowsTheAlertProbe(t *testing.T) {
	root := t.TempDir()
	const credential = "registrationCANARY0123456789"
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), "RELAIS_REDIS_TLS=1\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/relais/node.json"), `{"components":["control"],"alerts":"true"}`, 0o600)
	writeFile(t, filepath.Join(root, "run/relais/control.env"), "RELAIS_REDIS_USERNAME=control\nRELAIS_REDIS_PASSWORD=controlpassword123\nRELAIS_WORKER_CREDENTIAL="+
		credential+"\nRELAIS_SESSIONSTORE_KEY=c2Vzc2lvbi1rZXk=\n", 0o600)
	answers := map[string]string{"systemctl *": "MainPID=0\n", "journalctl *": "",
		"systemctl show relais-alerts.timer *": "ActiveState=inactive\nSubState=dead\nUnitFileState=disabled\nResult=success\nLastTriggerUSec=Fri 2026-12-18 08:59:30 UTC\nNextElapseUSecRealtime=\n",
		"systemctl show relais-alerts.service *": "ActiveState=inactive\nSubState=dead\nNRestarts=0\nExecMainStatus=0\n" +
			"ExecMainStartTimestamp=Fri 2026-12-18 08:59:30 UTC\nMainPID=0\nUnitFileState=static\nResult=success\n",
		"journalctl --no-pager -o short-iso-precise -u relais-alerts.timer *": "2026-12-18T09:00:01+00:00 host systemd[1]: Stopped relais-alerts.timer.\n",
		"journalctl --no-pager -o short-iso-precise -u relais-alerts.service *": "2026-12-18T08:59:31+00:00 host python3[7]: relais-alerts: publish failed: exit status 255\n" +
			"2026-12-18T08:59:32+00:00 host python3[7]: keep-1 " + credential + " keep-2\n",
	}
	for _, name := range []string{"relais-alerts.timer", "relais-alerts.service"} {
		shipped, err := os.ReadFile(filepath.Join("../../deploy/aws/units", name))
		require.NoError(t, err)
		writeFile(t, filepath.Join(root, "etc/systemd/system", name), string(shipped), 0o644)
		answers["systemctl cat --no-pager "+name] = "# /etc/systemd/system/" + name + "\n" + string(shipped)
	}
	run := fakeRunner(t, answers)
	output := filepath.Join(root, "control.txt")
	_, err := Write(context.Background(), Config{Role: "control", Since: time.Hour, Output: output, Root: root,
		Now: func() time.Time { return bundleNow }, Run: run, Stream: streamFrom(run), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	text := string(data)
	requireSections(t, text)
	require.NotContains(t, text, credential)
	for _, want := range []string{
		`alerts="true"`, "relais-alerts.timer: ActiveState=inactive SubState=dead UnitFileState=disabled Result=success LastTriggerUSec=Fri 2026-12-18 08:59:30 UTC",
		"relais-alerts.service: ActiveState=inactive", "Stopped relais-alerts.timer.",
		"relais-alerts: publish failed: exit status 255", "keep-1 [redacted] keep-2",
		"OnCalendar=*-*-* *:*:30", "AccuracySec=1s", "DynamicUser=yes", "StateDirectory=relais-alerts", "Environment=[omitted]", "ExecStart=[omitted]",
	} {
		require.Contains(t, text, want)
	}
	require.NotContains(t, text, "not installed on this host")
}

// Without a secret file the bundle cannot remove that value from the logs,
// so it writes nothing.
func TestBundleRefusesWhenASecretSourceIsMissing(t *testing.T) {
	relayEnv := "RELAIS_REDIS_USERNAME=relay\nRELAIS_REDIS_PASSWORD=p\n"
	for name, files := range map[string]map[string]string{
		"no /run/relais":              {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["relay"]}`},
		"no role env file":            {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["relay","worker"]}`, "run/relais/relay.env": relayEnv},
		"role env file empty":         {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["relay"]}`, "run/relais/relay.env": ""},
		"relay password quoted empty": {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["relay"]}`, "run/relais/relay.env": "RELAIS_REDIS_USERNAME=relay\nRELAIS_REDIS_PASSWORD=\"\"\n"},
		"signal token quoted empty":   {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["signal"]}`, "run/relais/signal.token": "''\n"},
		"relay password empty":        {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["relay"]}`, "run/relais/relay.env": "RELAIS_REDIS_USERNAME=relay\nRELAIS_REDIS_PASSWORD=\n"},
		"worker credential absent":    {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["worker"]}`, "run/relais/worker.env": relayEnv + "RELAIS_SESSIONSTORE_KEY=k\n"},
		"control key absent":          {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["control"]}`, "run/relais/control.env": relayEnv + "RELAIS_WORKER_CREDENTIAL=c\n"},
		"no signal token":             {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["signal"]}`, "run/relais/other": "x"},
		"signal token empty":          {"etc/relais/node.env": "X=1\n", "etc/relais/node.json": `{"components":["signal"]}`, "run/relais/signal.token": "\n"},
		"no local signal token":       {"state/config": "bin=/x\n", "state/secrets/sessionstore.key": "k", "state/secrets/worker.credential": "c"},
		"local signal token empty":    {"state/config": "bin=/x\n", "state/secrets/sessionstore.key": "k", "state/secrets/worker.credential": "c", "state/secrets/signal.token": " \n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for path, content := range files {
				writeFile(t, filepath.Join(root, path), content, 0o600)
			}
			c := Config{Role: "relay", Since: time.Hour, Output: filepath.Join(root, "b.txt"), Root: root,
				Run: fakeRunner(t, nil), Environ: func() []string { return nil }}
			if _, ok := files["state/config"]; ok {
				c.State = filepath.Join(root, "state")
			}
			_, err := Write(context.Background(), c)
			require.ErrorContains(t, err, "no bundle written")
			_, err = os.Stat(filepath.Join(root, "b.txt"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// Every event in the window is counted, also when the listing is clipped.
// A mode that writes no event lines reports the counts as unavailable, and a
// pause or dropped events mark them incomplete.
func TestFailureCountsCoverTheWholeWindow(t *testing.T) {
	logStart := "failure reporting on: one failure-report log line per failure class"
	for name, tc := range map[string]struct {
		startup, last string
		events        int
		want          []string
	}{
		"log": {startup: logStart, events: logLines + 3, want: []string{ // more than the listing keeps
			fmt.Sprintf("control_store_unavailable=%d last=2026-12-18T09:29:59Z\n", logLines+3),
			fmt.Sprintf("%d in the window, complete as far as the log shows; newest %d listed", logLines+3, logLines),
			"section=failures component=control source=file redaction=scrubbed truncated=true"}},
		"endpoint": {startup: "failure reporting on: sent to the -failure-report endpoint", events: 3, want: []string{
			"control_store_unavailable=unavailable (reporter mode=endpoint writes no failure-report lines)"}},
		"log and project": {startup: logStart + ", also sent to the Relais project at https://project.example/v1", events: 3,
			last: `2026/12/18 09:00:00 failure-report {"schema":2,"run":"9f86d081884c7d65","class":"control_store_recovered","at":"2026-12-18T09:00:00Z","dropped":0}`,
			want: []string{"reporter: mode=log+project state=on", "control_store_unavailable=3 last=2026-12-18T09:29:59Z\n",
				"control_store_recovered=1 last=2026-12-18T09:00:00Z\n", `"run":"9f86d081884c7d65"`, "4 in the window, complete as far as the log shows"}},
		"log and endpoint": {startup: logStart + ", also sent to the -failure-report endpoint", events: 3, want: []string{
			"reporter: mode=log+endpoint state=on", "3 in the window, complete as far as the log shows"}},
		"paused": {startup: "failure reporting paused: /etc/relais-failure-report-off exists; delete it to resume (one failure-report log line per failure class)",
			events: 3, want: []string{"control_store_unavailable=3 last=2026-12-18T09:29:59Z incomplete (control ran with reporting mode=log state=paused during the window)"}},
		"dropped": {startup: logStart, events: 1, last: `2026/12/18 09:00:00 failure-report {"schema":1,"class":"control_store_recovered","at":"2026-12-18T09:00:00Z","dropped":4}`,
			want: []string{"control_store_recovered=1 last=2026-12-18T09:00:00Z incomplete (the reporter dropped 4 events)"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			state := filepath.Join(root, "state")
			writeFile(t, filepath.Join(state, "config"), "bin="+filepath.Join(root, "bin")+"\nredis_port=16480\n", 0o600)
			for _, name := range localSecretFiles {
				writeFile(t, filepath.Join(state, "secrets", name), "secretvalue-"+name, 0o600)
			}
			var log strings.Builder
			log.WriteString(tc.startup + "\n")
			for i := range tc.events {
				log.WriteString(failureLine("control_store_unavailable", bundleNow.Add(-time.Duration(tc.events-i)*time.Second)) + "\n")
			}
			log.WriteString(tc.last + "\n")
			writeFile(t, filepath.Join(state, "logs/control.log"), log.String(), 0o600)
			output := filepath.Join(root, "b.txt")
			_, err := Write(context.Background(), Config{Role: "control", State: state, Control: "http://127.0.0.1:1", Since: 24 * time.Hour,
				Output: output, Root: root, Now: func() time.Time { return bundleNow }, Run: fakeRunner(t, nil), Environ: func() []string { return nil }})
			require.NoError(t, err)
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			for _, want := range tc.want {
				require.Contains(t, string(data), want)
			}
			if name == "endpoint" {
				require.NotContains(t, string(data), "control_store_recovered=0")
			}
		})
	}
}

func TestMainRefusesPositionalArgumentsAndBadWindow(t *testing.T) {
	var out strings.Builder
	ctx := context.Background()
	require.ErrorContains(t, Main(ctx, []string{"extra"}, "control", &out), "positional")
	require.ErrorContains(t, Main(ctx, []string{"-since=0s", "-state", t.TempDir()}, "control", &out), "-since must be positive")
	require.ErrorContains(t, Main(ctx, []string{"-state", t.TempDir()}, "worker", &out), "written by start.sh")
}

func TestCanceledBundleWritesNothing(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	writeFile(t, filepath.Join(state, "config"), "bin=/x\n", 0o600)
	for _, name := range localSecretFiles {
		writeFile(t, filepath.Join(state, "secrets", name), "secretvalue", 0o600)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	output := filepath.Join(root, "b.txt")
	var out strings.Builder
	require.ErrorIs(t, Main(ctx, []string{"-state", state, "-control", "http://127.0.0.1:1", "-o", output}, "control", &out), context.Canceled)
	_, err := os.Stat(output)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLocalLogsSkipLinks(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	writeFile(t, filepath.Join(state, "config"), "bin=/x\n", 0o600)
	for _, name := range localSecretFiles {
		writeFile(t, filepath.Join(state, "secrets", name), "secretvalue", 0o600)
	}
	writeFile(t, filepath.Join(root, "outside.txt"), "outsideLINKCANARY\n", 0o600)
	writeFile(t, filepath.Join(state, "logs/worker-1.log"), "worker ok\n", 0o600)
	require.NoError(t, os.Symlink(filepath.Join(root, "outside.txt"), filepath.Join(state, "logs/control.log")))
	require.NoError(t, os.Symlink(filepath.Join(root, "outside.txt"), filepath.Join(state, "logs/linked.log")))
	output := filepath.Join(root, "b.txt")
	_, err := Write(context.Background(), Config{Role: "control", State: state, Control: "http://127.0.0.1:1", Since: time.Hour,
		Output: output, Root: root, Now: func() time.Time { return bundleNow }, Run: fakeRunner(t, nil), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.NotContains(t, string(data), "outsideLINKCANARY")
	require.Contains(t, string(data), "worker ok")
	require.NotContains(t, string(data), "component=linked")
}

func TestLocalLogsDirectoryLinkIsRefused(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	writeFile(t, filepath.Join(state, "config"), "bin=/x\n", 0o600)
	for _, name := range localSecretFiles {
		writeFile(t, filepath.Join(state, "secrets", name), "secretvalue", 0o600)
	}
	writeFile(t, filepath.Join(root, "elsewhere/control.log"), "outsideDIRCANARY\nfailure reporting on: one failure-report log line per failure class\n", 0o600)
	require.NoError(t, os.Symlink(filepath.Join(root, "elsewhere"), filepath.Join(state, "logs")))
	output := filepath.Join(root, "b.txt")
	_, err := Write(context.Background(), Config{Role: "control", State: state, Control: "http://127.0.0.1:1", Since: time.Hour,
		Output: output, Root: root, Now: func() time.Time { return bundleNow }, Run: fakeRunner(t, nil), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.NotContains(t, string(data), "outsideDIRCANARY")
	require.Contains(t, string(data), "symbolic links are not followed")
}

// After a complete read the command's exit status counts; a command that
// closes its output before it exits is not killed.
func TestScanCommandWaitsForACompleteRead(t *testing.T) {
	h := &host{c: Config{Stream: streamCommand}}
	var lines []string
	visit := func(line string) bool { lines = append(lines, line); return true }
	require.NoError(t, h.scanCommand(context.Background(), visit, "sh", "-c", "echo one; exec 1>&-; sleep 0.3; exit 0"))
	require.Equal(t, []string{"one"}, lines)
	require.Error(t, h.scanCommand(context.Background(), visit, "sh", "-c", "echo two; exit 3"))
	stop := func(string) bool { return false }
	require.NoError(t, h.scanCommand(context.Background(), stop, "sh", "-c", "echo three; sleep 5"), "an intended early stop is not an error")
}

// The bundle's child processes (ps, systemctl, journalctl, a binary's
// -version) need no secret: they get this process's environment without its
// secret-named entries, whatever the entrypoint left in it.
func TestCommandsRunWithoutSecretEnvironment(t *testing.T) {
	secrets := map[string]string{
		"RELAIS_MODEL_API_KEY":         "modelKEYCANARY",
		"RELAIS_MODEL_TURN_CREDENTIAL": "turnCREDENTIALCANARY",
		"RELAIS_MODEL_TURN_USERNAME":   "turnUSERNAMECANARY",
		"RELAIS_SESSIONSTORE_KEY":      "storeKEYCANARY",
		"RELAIS_SESSIONSTORE_OLD_KEYS": "oldKEYSCANARY",
		"RELAIS_WORKER_CREDENTIAL":     "credentialCANARY",
		"RELAIS_REDIS_PASSWORD":        "passwordCANARY",
	}
	for name, value := range secrets {
		require.True(t, secretNamePattern.MatchString(name), "%s is a secret name", name)
		t.Setenv(name, value)
	}
	t.Setenv("RELAIS_REDIS_ADDR", "keptADDR")
	out, err := runCommand(context.Background(), "env")
	require.NoError(t, err)
	stream, err := streamCommand(context.Background(), "env")
	require.NoError(t, err)
	streamed, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	for source, env := range map[string]string{"runCommand": string(out), "streamCommand": string(streamed)} {
		for name, value := range secrets {
			require.False(t, strings.Contains(env, value), "%s: the child saw %s", source, name)
		}
		require.True(t, strings.Contains(env, "RELAIS_REDIS_ADDR=keptADDR"), "%s: other settings stay", source)
		require.True(t, strings.Contains(env, "LC_ALL=C"), "%s: the C locale", source)
	}
}

func TestScrubberRemovesEveryEncodingAndCredentialShape(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := newScrubber([]string{" " + base64.StdEncoding.EncodeToString(key) + "\n", "short"})
	for _, tc := range []struct{ in, want string }{
		{hex.EncodeToString(key), redacted},
		{strings.ToUpper(hex.EncodeToString(key)), redacted},
		{base64.RawURLEncoding.EncodeToString(key), redacted},
		{"short stays", "short stays"},
		{"RELAIS_REDIS_PASSWORD=abc def", "RELAIS_REDIS_PASSWORD=[redacted] def"},
		{`{"token": "a b", "n": 1}`, `{"token": [redacted], "n": 1}`},
		{"Authorization: Bearer abc.def", "Authorization: [redacted]"},
		{"https://user:pw@host/x", "https://[redacted]@host/x"},
		{`{"password":"a\" suffixCANARY"} keep`, `{"password":[redacted]} keep`},
		{`{'password':'a\' suffixCANARY'} keep`, `{'password':[redacted]} keep`},
		{`err {\"password\":\"a\\\" suffixCANARY\"} keep`, `err {\"password\":[redacted]} keep`},
		{`PASSWORD=\suffixCANARY keep`, `PASSWORD=[redacted] keep`},
		{`password=abc&user=w1 keep`, `password=[redacted]&user=w1 keep`}, // & separates query values
		{`{"token":null,"password":"one suffixCANARY"}`, `{"token":[redacted],"password":[redacted]}`},
		{`error "relay said password=abc", next`, `error "relay said password=[redacted]", next`},
		{`password=abc\u0026CANARY keep`, `password=[redacted] keep`},
		{"Authorization: Basic YTpi", "Authorization: [redacted]"},
		{"Basic token=CANARY7789", "Basic [redacted][redacted]"},
		{"proxy Basic YTpi ok", "proxy Basic [redacted] ok"},
		{"x\n" + strings.Repeat("Q", 64) + "\n" + strings.Repeat("Q", 64) + "\n" + strings.Repeat("R", 36) + "\n-----END PRIVATE KEY-----", "x\n[redacted private key]"},
		{"dial redis://:storepw@cache:6379 failed", "dial redis://[redacted]@cache:6379 failed"},
		{"Authorization: Basic dXNlcjpwYXNzd29yZA==", "Authorization: [redacted]"},
		{"proxy said Basic dXNlcjpwYXNzd29yZA== ok", "proxy said Basic [redacted] ok"},
		{"GET https://b.s3.amazonaws.com/k?X-Amz-Credential=AKIA%2F&X-Amz-Signature=abc done", "GET https://b.s3.amazonaws.com/k?[redacted] done"},
		{`err {\"password\":\"p&w\",\"n\":1}`, `err {\"password\":[redacted],\"n\":1}`},
		{"x -----BEGIN PRIVATE KEY-----\n" + strings.Repeat("Q", 64) + "\nafter it.", "[redacted private key]\nafter it."},
		{"cut:\n" + strings.Repeat("Q", 64) + "\n" + strings.Repeat("R", 40) + "==\n-----END EC PRIVATE KEY-----\nafter it.", "cut:\n[redacted private key]\nafter it."},
		{"session_store_keys={", "session_store_keys={"},
		{"call=abc worker=w1 address=10.0.0.1:1", "call=abc worker=w1 address=10.0.0.1:1"},
	} {
		require.Equal(t, tc.want, s.text(tc.in), tc.in)
	}
}

func TestUnitFilterOmitsContinuationsAndUnparsedLines(t *testing.T) {
	in := "[Service]\nUser=relais\nExecStart=/opt/relais/bin/relais-worker \\\n  -bridge-dev-token abcdefghCANARY -name=w1 \\\n  -agent=echo\n" +
		"Description=after \\\n  continued=CANARY2\nBad-Name=CANARY3\n  Restart=always\nRestart=on-failure"
	require.Equal(t, "[Service]\nUser=relais\nExecStart=[omitted]\n[omitted]\n[omitted]\nDescription=after \\\n[omitted]\n[omitted]\nRestart=always\nRestart=on-failure",
		filterUnit(in))
	// systemd skips comments inside a continuation; the next line still continues it.
	require.Equal(t, "ExecStart=[omitted]\n[omitted]\n[omitted]\n[omitted]\nUser=relais",
		filterUnit("ExecStart=/x -bridge-dev-token \\\n# comment\n; comment\nUser=abcdefghCANARY\nUser=relais"))
}

// Real keys, whole or with the BEGIN or END part cut off, leave no key text.
func TestScrubberRemovesRealPrivateKeys(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(ec)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	for name, block := range map[string]*pem.Block{
		"P-521": {Type: "EC PRIVATE KEY", Bytes: der},
		"RSA":   {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)},
	} {
		lines := strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(block))), "\n")
		body := lines[1 : len(lines)-1]
		// A known value inside the block must not split it before the key pass.
		s := newScrubber([]string{body[1]})
		for cut, text := range map[string]string{
			"whole":       strings.Join(lines, "\n"),
			"no BEGIN":    strings.Join(lines[1:], "\n"),
			"no END":      strings.Join(lines[:len(lines)-1], "\n"),
			"journal END": strings.Join(body, "\n") + "\n2026-12-18T09:00:00+00:00 host relais[1]: " + lines[len(lines)-1],
			"indented":    "  " + strings.Join(lines, "\n  "),
			"blank line":  lines[0] + "\n\n" + strings.Join(lines[1:], "\n"),
		} {
			out := s.text("key follows:\n" + text + "\nkey done.")
			require.Equal(t, "key follows:\n[redacted private key]\nkey done.", out, "%s %s", name, cut)
		}
	}
}

// The final pass keeps the status JSON valid around a removed value.
func TestStatusStaysValidJSON(t *testing.T) {
	for _, statusError := range []string{"password=abc", `error "relay said password=abc", next`} {
		root := t.TempDir()
		state := filepath.Join(root, "state")
		writeFile(t, filepath.Join(state, "config"), "bin=/x\n", 0o600)
		for _, name := range localSecretFiles {
			writeFile(t, filepath.Join(state, "secrets", name), "secretvalue", 0o600)
		}
		server := fakeControl(t, statusError, "outside")
		output := filepath.Join(root, "b.txt")
		_, err := Write(context.Background(), Config{Role: "control", State: state, Control: server.URL, Since: time.Hour, Output: output,
			Root: root, Now: func() time.Time { return bundleNow }, Run: fakeRunner(t, nil), Client: server.Client(), Environ: func() []string { return nil }})
		require.NoError(t, err)
		data, err := os.ReadFile(output)
		require.NoError(t, err)
		_, body, _ := strings.Cut(sectionText(string(data), "status"), "(allowlisted fields)\n")
		require.Contains(t, body, "password=[redacted]")
		require.True(t, json.Valid([]byte(body)), body)
	}
}

// A registered PKCS#8 key with a blank line after BEGIN is removed whole from
// a status error, and a copy whose BEGIN line was cut off leaves no body line.
func TestRegisteredPrivateKeyLeavesNoBody(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))), "\n")
	body := lines[1 : len(lines)-1]
	// The file's other text is part of the same secret value; only the
	// exact-value pass, run first, removes it.
	withBlank := lines[0] + "\n\n" + strings.Join(lines[1:], "\n") + "\nnote: TRAILCANARY rotate yearly\n"
	root := t.TempDir()
	server := fakeControl(t, withBlank, "outside")
	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), "CONTROL_PRIVATE="+host+"\nCONTROL_HTTP_PORT="+port+"\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/relais/node.json"), `{"components":["control"]}`, 0o600)
	writeFile(t, filepath.Join(root, "run/relais/control.env"), "RELAIS_REDIS_USERNAME=control\nRELAIS_REDIS_PASSWORD=p\n"+
		"RELAIS_WORKER_CREDENTIAL=c\nRELAIS_SESSIONSTORE_KEY=k\n", 0o600)
	writeFile(t, filepath.Join(root, "run/relais/custom.pem"), withBlank, 0o600)
	clipped := strings.Join(lines[2:], "\n") // BEGIN and the first body line cut off
	run := fakeRunner(t, map[string]string{
		"systemctl show *": "MainPID=0\n",
		"journalctl --no-pager -o short-iso-precise -u relais-control.service *": "2026-12-18T09:00:00+00:00 host relais-control[1]: tls key:\n" + clipped + "\nkeep after.\n",
	})
	output := filepath.Join(root, "b.txt")
	_, err = Write(context.Background(), Config{Role: "control", Since: time.Hour, Output: output, Root: root,
		Now: func() time.Time { return bundleNow }, Run: run, Stream: streamFrom(run), Client: server.Client(), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	text := string(data)
	for _, line := range body {
		if len(line) >= 8 {
			require.NotContains(t, text, line)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		require.NotEqual(t, body[len(body)-1], strings.TrimSpace(line), "the short last body line survived")
	}
	_, status, _ := strings.Cut(sectionText(text, "status"), "(allowlisted fields)\n")
	require.Contains(t, status, `"error": "relay refused [redacted]`)
	require.NotContains(t, text, "TRAILCANARY")
	require.Contains(t, text, "tls key:\n[redacted private key]\nkeep after.")
}

// The journal's --until takes whole seconds: a pause just before a
// fractional window start still counts, and a line at the start does not
// replace it.
func TestJournalSettingAtAFractionalWindowStart(t *testing.T) {
	now := bundleNow.Add(800 * time.Millisecond)
	since := now.Add(-time.Hour)
	stamp := func(d time.Duration) string {
		at := since.Add(d)
		return fmt.Sprintf("%d.%06d host relais-control[1]: ", at.Unix(), at.Nanosecond()/1000)
	}
	paused := stamp(-600*time.Millisecond) + "failure reporting paused: /etc/relais-failure-report-off exists; delete it to resume (one failure-report log line per failure class)"
	logOn := stamp(100*time.Millisecond) + "failure reporting on: one failure-report log line per failure class"
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "etc/relais/node.env"), "X=1\n", 0o644)
	writeFile(t, filepath.Join(root, "etc/relais/node.json"), `{"components":["control"]}`, 0o600)
	writeFile(t, filepath.Join(root, "run/relais/control.env"), "RELAIS_REDIS_USERNAME=control\nRELAIS_REDIS_PASSWORD=p\n"+
		"RELAIS_WORKER_CREDENTIAL=c\nRELAIS_SESSIONSTORE_KEY=k\n", 0o600)
	run := fakeRunner(t, map[string]string{
		"systemctl show *": "MainPID=0\n",
		"journalctl --no-pager -o short-unix -u relais-control.service --since @" + fmt.Sprint(since.Unix()): paused + "\n" + logOn + "\n",
		"journalctl --no-pager -o short-unix -r -u relais-control.service --until @" + fmt.Sprint(since.Unix()+1): logOn + "\n" + paused + "\n" +
			stamp(-time.Hour) + "failure reporting on: one failure-report log line per failure class\n",
	})
	output := filepath.Join(root, "b.txt")
	_, err := Write(context.Background(), Config{Role: "control", Control: "http://127.0.0.1:1", Since: time.Hour, Output: output, Root: root,
		Now: func() time.Time { return now }, Run: run, Stream: streamFrom(run), Environ: func() []string { return nil }})
	require.NoError(t, err)
	data, err := os.ReadFile(output)
	require.NoError(t, err)
	require.Contains(t, string(data), "0 in the window, incomplete (control ran with reporting mode=log state=paused during the window)")
}

// The setting in effect at the window start and every start inside it count;
// older starts do not. Local log times are this host's local time.
func TestReporterSettingDuringTheWindow(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("UTC-8", -8*3600) // not UTC, so a UTC parse would misplace the window
	t.Cleanup(func() { time.Local = saved })
	stamp := func(d time.Duration) string {
		return bundleNow.Add(d).In(time.Local).Format("2006/01/02 15:04:05") + " "
	}
	paused := "failure reporting paused: /etc/relais-failure-report-off exists; delete it to resume (one failure-report log line per failure class)"
	logOn := "failure reporting on: one failure-report log line per failure class"
	endpoint := "failure reporting on: sent to the -failure-report endpoint"
	for name, tc := range map[string]struct{ previous, current, want string }{
		"paused yesterday, normal restart before the window": {stamp(-26*time.Hour) + paused, stamp(-2*time.Hour) + logOn,
			"0 in the window, complete as far as the log shows"},
		"endpoint start, then log restart in the window": {"", stamp(-50*time.Minute) + endpoint + "\n" + stamp(-20*time.Minute) + logOn,
			"0 in the window, incomplete (control ran with reporting mode=endpoint state=on during the window)"},
		"endpoint in effect at the window start": {stamp(-2*time.Hour) + endpoint, stamp(-20*time.Minute) + logOn,
			"0 in the window, incomplete (control ran with reporting mode=endpoint state=on during the window)"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			state := filepath.Join(root, "state")
			writeFile(t, filepath.Join(state, "config"), "bin=/x\n", 0o600)
			for _, name := range localSecretFiles {
				writeFile(t, filepath.Join(state, "secrets", name), "secretvalue", 0o600)
			}
			writeFile(t, filepath.Join(state, "logs/control.previous.log"), tc.previous+"\n", 0o600)
			writeFile(t, filepath.Join(state, "logs/control.log"), tc.current+"\n", 0o600)
			output := filepath.Join(root, "b.txt")
			_, err := Write(context.Background(), Config{Role: "control", State: state, Control: "http://127.0.0.1:1", Since: time.Hour,
				Output: output, Root: root, Now: func() time.Time { return bundleNow }, Run: fakeRunner(t, nil), Environ: func() []string { return nil }})
			require.NoError(t, err)
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Contains(t, string(data), tc.want)
		})
	}
}

// A log line that JSON-encodes a secret escapes its quotes and backslashes.
func TestScrubberRemovesJSONEscapedValues(t *testing.T) {
	s := newScrubber([]string{`pa"ss\word&12`})
	require.Equal(t, `agent said {"msg":"[redacted] ok"}`, s.text(`agent said {"msg":"pa\"ss\\word&12 ok"}`))
}

func TestArgvKeepsOnlyAllowlistedValues(t *testing.T) {
	require.Equal(t, "relais-worker -name=w1 -standby --bridge-dev-token=[omitted] [omitted] [omitted]",
		redactArgv([]string{"/opt/relais-worker", "-name", "w1", "-standby", "--bridge-dev-token", "x", "y", "-failure-report=off"}))
	require.Equal(t, "relais-worker -failure-report=off -redis-cluster=true -bridge-dev-token=[omitted] -name=w1",
		redactArgv([]string{"relais-worker", "-failure-report=off", "-redis-cluster=true", "-bridge-dev-token", "-abcdefghijklmnop", "-name", "w1"}))
	require.Equal(t, "relais-worker -name=w1 -- [omitted] [omitted]",
		redactArgv([]string{"relais-worker", "-name", "w1", "--", "-token", "secretpositional"}))
}

// The docs list every section; a test fails when they differ.
func TestDocumentedSectionsMatchBundle(t *testing.T) {
	body, err := os.ReadFile("../../docs/install.md")
	require.NoError(t, err)
	_, section, ok := strings.Cut(string(body), "\n## Support bundle\n")
	require.True(t, ok, "install guide has no Support bundle section")
	section, _, _ = strings.Cut(section, "\n## ")
	var documented []string
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "| `") {
			documented = append(documented, strings.Trim(strings.TrimSpace(strings.Split(line, "|")[1]), "`"))
		}
	}
	require.Equal(t, Sections, documented, "sections and docs/install.md#support-bundle differ")
}
