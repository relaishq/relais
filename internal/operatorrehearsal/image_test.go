package operatorrehearsal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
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
	script := "#!/bin/sh\nplain=false\nfor arg do\ncase \"$arg\" in --progress=plain) plain=true;; --quiet|-q) exit 2;; esac\ndone\n" +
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

func TestStorePullRetriesOnceAndPrintsItsCause(t *testing.T) {
	ecr := CommandResult{Code: code(1), Stderr: []byte("Error response from daemon: toomanyrequests: Rate exceeded")}
	containerd := CommandResult{Code: code(1), Stderr: []byte(`Error response from daemon: failed to resolve reference "public.ecr.aws/valkey/valkey:9.0.6": unexpected status from HEAD request to https://public.ecr.aws/v2/valkey/valkey/manifests/9.0.6: 429 Too Many Requests`)}
	timeout := CommandResult{Code: code(1), Stderr: []byte("Error response from daemon: Get \"https://public.ecr.aws/v2/\": net/http: TLS handshake timeout")}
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
		{"rate-limited then other failure", []CommandResult{ecr, timeout}, time.Minute, "container-step-failed:store-pull", "TLS handshake timeout"},
		{"stays failed", []CommandResult{timeout, timeout}, time.Minute, "container-step-failed:store-pull", "TLS handshake timeout"},
		{"unconfirmed", []CommandResult{{Err: errors.New("lost exit status"), Stderr: ecr.Stderr}}, time.Minute, "container-step-failed:store-pull", "incomplete output suppressed"},
		{"truncated", []CommandResult{{Code: code(1), Truncated: true, Stderr: ecr.Stderr}}, time.Minute, "container-step-failed:store-pull", "incomplete output suppressed"},
		{"deadline during backoff", []CommandResult{ecr}, time.Second, context.DeadlineExceeded.Error(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				var pulls []time.Time
				var secret string
				ran := false
				d := storeBootDeployment(t, &log, func(c Command) (CommandResult, bool) {
					switch c.Label {
					case "store-pull":
						if !slices.Equal(c.Args, []string{"docker", "pull", storeImage}) || ran {
							t.Fatalf("pull %v after run %t", c.Args, ran)
						}
						if len(pulls) >= len(tc.results) {
							t.Fatalf("unexpected pull after %d attempts", len(pulls))
						}
						pulls = append(pulls, time.Now())
						r := tc.results[len(pulls)-1]
						r.Stderr = append(slices.Clip(r.Stderr), []byte(" "+secret)...)
						return r, true
					case "store":
						ran = true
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
					require.EqualError(t, err, tc.want)
					require.False(t, ran, "store ran after a failed pull")
				}
				require.Len(t, pulls, len(tc.results))
				if len(pulls) == 2 {
					require.Equal(t, 30*time.Second, pulls[1].Sub(pulls[0]))
				}
				require.Contains(t, log.String(), tc.printed)
				require.NotContains(t, log.String(), secret)
				if tc.printed != "" && tc.printed != "incomplete output suppressed" {
					require.Contains(t, log.String(), "container step store-pull failed exit_status=1 truncated=false\nstdout:\n\nstderr:\n")
					require.Contains(t, log.String(), "[secret]")
				}
			})
		})
	}
	require.Equal(t, registryRateLimited, PublicCode(registryRateLimited))
}
