package operatorrehearsal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestBootRetriesOnlyBaseImageRateLimits(t *testing.T) {
	throttled := CommandResult{Code: code(1), Stderr: []byte("#2 ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/library/base/manifests/tag: 429 Too Many Requests")}
	ecrThrottled := CommandResult{Code: code(1), Stderr: []byte("#2 ERROR: unexpected status from HEAD request to https://public.ecr.aws/v2/amazonlinux/amazonlinux/manifests/tag: 429 Too Many Requests")}
	hubThrottled := CommandResult{Code: code(1), Stderr: []byte("#2 ERROR: failed to copy: httpReadSeeker: failed open: unexpected status code: toomanyrequests: You have reached your pull rate limit")}
	packageLimit := CommandResult{Code: code(1), Stderr: []byte("#2 [internal] load metadata for docker.io/library/base:tag\n#2 DONE\n#4 ERROR: package mirror: 429 Too Many Requests")}
	packageCode := CommandResult{Code: code(1), Stderr: []byte("#4 12.3 ERROR: package mirror replied toomanyrequests")}
	for _, tc := range []struct {
		name     string
		results  []CommandResult
		deadline time.Duration
		want     string
	}{
		{"recovered", []CommandResult{throttled, {Code: code(0)}}, time.Minute, ""},
		{"recovered from ECR Public", []CommandResult{ecrThrottled, {Code: code(0)}}, time.Minute, ""},
		{"recovered from registry error code", []CommandResult{hubThrottled, {Code: code(0)}}, time.Minute, ""},
		{"package mirror", []CommandResult{packageLimit}, time.Minute, "container-step-failed:image"},
		{"package mirror error code", []CommandResult{packageCode}, time.Minute, "container-step-failed:image"},
		{"different second failure", []CommandResult{throttled, packageLimit}, time.Minute, "container-step-failed:image"},
		{"unconfirmed", []CommandResult{{Err: errors.New("lost exit status"), Stderr: throttled.Stderr}}, time.Minute, "container-step-failed:image"},
		{"truncated", []CommandResult{{Code: code(1), Truncated: true, Stderr: throttled.Stderr}}, time.Minute, "container-step-failed:image"},
		{"deadline during backoff", []CommandResult{throttled}, time.Second, context.DeadlineExceeded.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				hosts := &serialBootRunner{runner: &bootRunner{}}
				d := identityDeployment(t, commandRunner(func(ctx context.Context, c Command) CommandResult {
					if c.Label != "image" {
						return hosts.Run(ctx, c)
					}
					if attempts >= len(tc.results) {
						t.Fatalf("unexpected build after %d attempts", attempts)
					}
					attempts++
					return tc.results[attempts-1]
				}))
				data := []byte("release archive")
				if err := os.WriteFile(d.Archive, data, 0600); err != nil {
					t.Fatal(err)
				}
				d.Topology.Config.ArchiveSHA256 = hash(data)
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				err := d.Boot(ctx)
				if tc.want == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.want)
				}
				require.Equal(t, len(tc.results), attempts)
			})
		})
	}
}

func TestImageUsesAL2023CurlProvider(t *testing.T) {
	raw, err := assets.ReadFile("assets/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range strings.Fields(string(raw)) {
		if word == "curl" || word == "--allowerasing" {
			t.Fatal("image must retain the base curl-minimal provider")
		}
	}
}

func TestRehearsalLeavesNftInstallationToSSMRelayBoot(t *testing.T) {
	raw, err := assets.ReadFile("assets/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "RUN ") && strings.Contains(line, "dnf install") && strings.Contains(line, "nftables") {
			t.Fatal("image pre-installs the relay isolation prerequisite")
		}
	}
	if !strings.Contains(string(raw), "RUN ! command -v nft\n") {
		t.Fatal("image must refuse an already installed nft")
	}
	c := fixtureConfig()
	c.RelayTwo = true
	topology, err := Load(os.DirFS("../.."), c)
	if err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"relay", "relay-two"} {
		var node struct {
			SSM        string   `json:"ssm"`
			Components []string `json:"components"`
		}
		if err := json.Unmarshal([]byte(topology.Hosts[slot].Metadata.Files["/etc/relais/node.json"].Content), &node); err != nil {
			t.Fatal(err)
		}
		if node.SSM != "true" || !slices.Equal(node.Components, []string{"relay"}) {
			t.Fatalf("%s does not select the template's operator relay install: %+v", slot, node)
		}
	}
}

func TestImageBuildFailurePrintsPlainRedactedStreams(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "release.tar.gz")
	data := []byte("digest-bound image fixture")
	if err := os.WriteFile(archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	topology := fixtureTopology(t)
	sum := sha256.Sum256(data)
	topology.Config.ArchiveSHA256 = hex.EncodeToString(sum[:])
	layout, err := Layout([]int{0, 1, 2, 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	secret := topology.Secrets["WorkerPassword"]
	// Exercise the real subprocess capture through Boot, without invoking Docker.
	// Each stream exceeds the host-protocol budget, as package transaction logs can.
	script := "#!/bin/sh\n[ \"$1\" != inspect ] || exit 0\nplain=false\nfor arg do\ncase \"$arg\" in --progress=plain) plain=true;; --quiet|-q) exit 2;; esac\ndone\n" +
		"if [ \"$plain\" != true ]; then printf 'plain progress required\\n' >&2; exit 2; fi\n" +
		"printf '%s\\n' " + quote(strings.Repeat("package transaction stdout\n", 2000)) + " " + quote("image stdout "+secret) + "\n" +
		"printf '%s\\n' " + quote(strings.Repeat("package transaction stderr\n", 2000)) + " " + quote("image stderr "+secret) + " " + quote("dnf transaction failed: package conflict") + " >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var log bytes.Buffer
	d, err := NewDeployment(topology, filepath.Join(dir, "work"), archive, layout, LocalRunner{}, &log)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Boot(context.Background()); err == nil || err.Error() != "container-step-failed:image" {
		t.Fatal(err)
	}
	for _, expected := range []string{"container step image failed", "stdout:\npackage transaction stdout", "image stdout [secret]", "stderr:\npackage transaction stderr", "image stderr [secret]", "dnf transaction failed: package conflict"} {
		if !strings.Contains(log.String(), expected) {
			t.Fatalf("image failure lost diagnostic %q (captured %d bytes)", expected, log.Len())
		}
	}
	if strings.Contains(log.String(), secret) {
		t.Fatal("image failure disclosed a secret")
	}
}

// storeBootDeployment boots against the recording fake; store decides the
// result of each store-image command, keyed by label.
func storeBootDeployment(t *testing.T, log *bytes.Buffer, store func(Command) (CommandResult, bool)) *Deployment {
	t.Helper()
	hosts := &serialBootRunner{runner: &bootRunner{}}
	d := identityDeployment(t, commandRunner(func(ctx context.Context, c Command) CommandResult {
		if r, ok := store(c); ok {
			return r
		}
		return hosts.Run(ctx, c)
	}))
	d.Diagnostics = log
	data := []byte("release archive")
	if err := os.WriteFile(d.Archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	d.Topology.Config.ArchiveSHA256 = hash(data)
	return d
}

// Characterizes #778: docker run exits 125 when it cannot create the container,
// and that status suppresses its streams, so the job log shows no cause.
func TestStoreRunExit125IsUnclassifiedWithSuppressedOutput(t *testing.T) {
	var log bytes.Buffer
	d := storeBootDeployment(t, &log, func(c Command) (CommandResult, bool) {
		if c.Label != "store" {
			return CommandResult{}, false
		}
		return CommandResult{Code: code(125), Stderr: []byte("docker: Error response from daemon: toomanyrequests: Rate exceeded")}, true
	})
	err := d.Boot(t.Context())
	require.EqualError(t, err, "container-step-failed:store")
	require.Equal(t, "unclassified", PublicCode(err.Error()))
	require.Contains(t, log.String(), "container step store failed exit_status=125 truncated=false\nstdout/stderr: incomplete output suppressed\n")
	require.NotContains(t, log.String(), "toomanyrequests")
}

// imagePins returns name to tag@digest from the pin file.
func imagePins(t *testing.T) map[string]string {
	t.Helper()
	raw, err := assets.ReadFile("assets/images.txt")
	require.NoError(t, err)
	pins := map[string]string{}
	for line := range strings.Lines(string(raw)) {
		name, image, _ := strings.Cut(strings.TrimSpace(line), " ")
		pins[name] = image
	}
	return pins
}

// The host build and the store use tags; each tag must be a pinned one.
func TestEveryRegistryImageIsPinnedByDigest(t *testing.T) {
	dockerfile, err := assets.ReadFile("assets/Dockerfile")
	require.NoError(t, err)
	var from []string
	for line := range strings.Lines(string(dockerfile)) {
		if strings.HasPrefix(line, "FROM ") || strings.Contains(line, "syntax=") || strings.Contains(line, "--from=") {
			from = append(from, strings.TrimSpace(line))
		}
	}
	pins := imagePins(t)
	require.Len(t, pins, 2)
	for name, tag := range map[string]string{"base": strings.TrimPrefix(from[0], "FROM "), "store": storeImage} {
		require.Regexp(t, "^"+regexp.QuoteMeta(tag)+"@sha256:[0-9a-f]{64}$", pins[name])
	}
	require.Len(t, from, 1, "another image source needs a pin")
}

func TestBootContactsNoRegistryForLocalImages(t *testing.T) {
	built, stored := false, false
	d := storeBootDeployment(t, &bytes.Buffer{}, func(c Command) (CommandResult, bool) {
		// Hosts boot in parallel; these two steps do not.
		switch c.Label {
		case "image":
			built = true
		case "store":
			stored = true
		}
		if c.Args[1] == "pull" || slices.Contains(c.Args, "--pull") {
			t.Fatalf("registry contacted for a local image: %v", c.Args)
		}
		return CommandResult{}, false
	})
	require.NoError(t, d.Boot(t.Context()))
	require.True(t, built && stored)
}

// Runs the composite's own scripts against a recording docker.
func TestImageActionPullsByDigestOnlyOnACacheMiss(t *testing.T) {
	raw, err := os.ReadFile("../../.github/actions/rehearsal-images/action.yml")
	require.NoError(t, err)
	var action struct {
		Runs struct {
			Steps []struct {
				ID, If, Uses, Run string
				ContinueOnError   bool `yaml:"continue-on-error"`
				With              map[string]string
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &action))
	steps := action.Runs.Steps
	require.Len(t, steps, 4)
	restore, load, pull, save := steps[0], steps[1], steps[2], steps[3]
	require.Regexp(t, "^actions/cache/restore@[0-9a-f]{40}$", restore.Uses)
	require.Regexp(t, "^actions/cache/save@[0-9a-f]{40}$", save.Uses)
	require.Contains(t, restore.With["key"], "hashFiles('internal/operatorrehearsal/assets/images.txt')")
	require.Equal(t, restore.With["path"], save.With["path"])
	require.Equal(t, "steps.cache.outputs.cache-hit == 'true'", load.If)
	require.Equal(t, "steps.cache.outputs.cache-hit != 'true'", pull.If)
	require.Equal(t, "steps.pull.outcome == 'success'", save.If)
	require.True(t, load.ContinueOnError && pull.ContinueOnError, "a registry failure must reach the rehearsal's own classification")

	run := func(t *testing.T, script, fail string) (string, error) {
		dir := t.TempDir()
		for name, body := range map[string]string{
			"docker":  "#!/bin/sh\necho \"$*\" >> \"$RUNNER_TEMP/calls\"\ncase \"$*\" in $FAIL) exit 1;; esac\n",
			"timeout": "#!/bin/sh\nshift\nexec \"$@\"\n",
		} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0700))
		}
		cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", script)
		cmd.Dir = "../.."
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "RUNNER_TEMP="+dir, "FAIL="+fail)
		runErr := cmd.Run()
		calls, err := os.ReadFile(filepath.Join(dir, "calls"))
		require.NoError(t, err)
		return strings.ReplaceAll(string(calls), dir, "TEMP"), runErr
	}
	pins := imagePins(t)
	base, _, _ := strings.Cut(pins["base"], "@")
	store, _, _ := strings.Cut(pins["store"], "@")
	pulls := "pull " + pins["base"] + "\ntag " + pins["base"] + " " + base + "\npull " + pins["store"] + "\n"

	calls, err := run(t, load.Run, "none")
	require.NoError(t, err)
	require.Equal(t, "load --input TEMP/rehearsal-images.tar\n", calls)
	calls, err = run(t, pull.Run, "none")
	require.NoError(t, err)
	require.Equal(t, pulls+"tag "+pins["store"]+" "+store+"\nsave --output TEMP/rehearsal-images.tar "+base+" "+store+"\n", calls)
	// A partial set is never saved: the step fails before docker save.
	calls, err = run(t, pull.Run, "pull*valkey*")
	require.Error(t, err)
	require.Equal(t, pulls, calls)
}

func TestMissingImagePullRetriesOnceAndPrintsItsCause(t *testing.T) {
	ecr := CommandResult{Code: code(1), Stderr: []byte("Error response from daemon: toomanyrequests: Rate exceeded")}
	containerd := CommandResult{Code: code(1), Stderr: []byte(`Error response from daemon: failed to resolve reference "public.ecr.aws/valkey/valkey:9.0.6": unexpected status from HEAD request to https://public.ecr.aws/v2/valkey/valkey/manifests/9.0.6: 429 Too Many Requests`)}
	timeout := CommandResult{Code: code(1), Stderr: []byte("Error response from daemon: Get \"https://public.ecr.aws/v2/\": net/http: TLS handshake timeout")}
	pins := imagePins(t)
	uses := map[string]string{"base": "image", "store": "store"}
	for _, tc := range []struct {
		name     string
		results  []CommandResult
		deadline time.Duration
		want     string
		printed  string
	}{
		{"pulled", []CommandResult{{Code: code(0)}}, time.Minute, "", ""},
		{"recovered from 429", []CommandResult{ecr, {Code: code(0)}}, time.Minute, "", "toomanyrequests: Rate exceeded"},
		{"recovered from transient error", []CommandResult{timeout, {Code: code(0)}}, time.Minute, "", "TLS handshake timeout"},
		{"stays rate-limited", []CommandResult{ecr, containerd}, time.Minute, registryRateLimited, "429 Too Many Requests"},
		{"rate-limited then other failure", []CommandResult{ecr, timeout}, time.Minute, "container-step-failed:PULL", "TLS handshake timeout"},
		{"stays failed", []CommandResult{timeout, timeout}, time.Minute, "container-step-failed:PULL", "TLS handshake timeout"},
		{"unconfirmed", []CommandResult{{Err: errors.New("lost exit status"), Stderr: ecr.Stderr}}, time.Minute, "container-step-failed:PULL", "incomplete output suppressed"},
		{"truncated", []CommandResult{{Code: code(1), Truncated: true, Stderr: ecr.Stderr}}, time.Minute, "container-step-failed:PULL", "incomplete output suppressed"},
		{"deadline during backoff", []CommandResult{ecr}, time.Second, context.DeadlineExceeded.Error(), ""},
	} {
		for name := range pins {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var log bytes.Buffer
					var pulls []time.Time
					var secret string
					ran, tagged := false, false
					d := storeBootDeployment(t, &log, func(c Command) (CommandResult, bool) {
						switch c.Label {
						case name + "-local":
							return CommandResult{Code: code(1), Stderr: []byte("Error: No such image")}, true
						case name + "-pull":
							if !slices.Equal(c.Args, []string{"docker", "pull", pins[name]}) || ran || tagged {
								t.Fatalf("pull %v after run %t", c.Args, ran)
							}
							if len(pulls) >= len(tc.results) {
								t.Fatalf("unexpected pull after %d attempts", len(pulls))
							}
							pulls = append(pulls, time.Now())
							r := tc.results[len(pulls)-1]
							r.Stderr = append(slices.Clip(r.Stderr), []byte(" "+secret)...)
							return r, true
						case name + "-tag":
							tag, _, _ := strings.Cut(pins[name], "@")
							tagged = slices.Equal(c.Args, []string{"docker", "tag", pins[name], tag})
						case uses[name]:
							ran = true
							require.True(t, tagged, "image used before its local tag exists")
						}
						return CommandResult{}, false
					})
					secret = d.Topology.Secrets["WorkerPassword"]
					ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
					defer cancel()
					err := d.Boot(ctx)
					if tc.want == "" {
						require.NoError(t, err)
					} else {
						require.EqualError(t, err, strings.ReplaceAll(tc.want, "PULL", name+"-pull"))
						require.False(t, ran, "image used after a failed pull")
					}
					require.Len(t, pulls, len(tc.results))
					if len(pulls) == 2 {
						require.Equal(t, 30*time.Second, pulls[1].Sub(pulls[0]))
					}
					require.Contains(t, log.String(), tc.printed)
					require.NotContains(t, log.String(), secret)
					if tc.printed != "" && tc.printed != "incomplete output suppressed" {
						require.Contains(t, log.String(), "container step "+name+"-pull failed exit_status=1 truncated=false\nstdout:\n\nstderr:\n")
						require.Contains(t, log.String(), "[secret]")
					}
				})
			})
		}
	}
	require.Equal(t, registryRateLimited, PublicCode(registryRateLimited))
}

// A boot step that runs into its own timeout exits 124. Its log is the only
// evidence of the cause (#727), but the stop can cut a secret short.
func TestTimedOutStepShowsCompleteLinesWithoutSecrets(t *testing.T) {
	var log bytes.Buffer
	var secret string
	d := storeBootDeployment(t, &log, func(c Command) (CommandResult, bool) {
		if c.Label != "store" {
			return CommandResult{}, false
		}
		return CommandResult{Code: code(124), Stdout: []byte("waiting for relay\ntoken " + secret + "\nsplit " + secret[:12] + "\nlast " + secret[:6]), Stderr: []byte("unit is activating\nseven " + secret[:7] + "\neight " + secret[:8] + "\n")}, true
	})
	secret = d.Topology.Secrets["WorkerPassword"]
	require.EqualError(t, d.Boot(t.Context()), "container-step-failed:store")
	require.Contains(t, log.String(), "waiting for relay\n")
	require.Contains(t, log.String(), "token [secret]\n")
	require.Equal(t, 2, strings.Count(log.String(), "[line with part of a secret]\n"))
	require.Contains(t, log.String(), "unit is activating\n")
	require.Contains(t, log.String(), "seven "+secret[:7]+"\n")
	require.NotContains(t, log.String(), secret[:8])
	require.NotContains(t, log.String(), "last ")
	complete := []byte("complete\n")
	for name, result := range map[string]CommandResult{
		"lost result": {Code: code(124), Err: errors.New("lost"), Stdout: complete},
		"truncated":   {Code: code(124), Truncated: true, Stdout: complete},
		"too long":    {Code: code(124), Stdout: complete, Stderr: bytes.Repeat([]byte("x\n"), 10)},
	} {
		require.Equal(t, "stdout/stderr: incomplete output suppressed\n", d.Topology.diagnosticStreamsLimit(result, 15), name)
	}
}
