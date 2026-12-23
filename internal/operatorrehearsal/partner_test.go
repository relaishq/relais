package operatorrehearsal

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/relaishq/relais/pkg/callharness"
)

const partnerAgentName = "delayed-loopback/v1"

func partnerConfig(artifactSHA string) Config {
	c := fixtureConfig()
	c.WorkerArtifactURL, c.WorkerArtifactSHA256, c.WorkerAgent = ArtifactURL, artifactSHA, partnerAgentName
	return c
}

func TestPartnerTemplateSelectsCustomWorkerOnOneRelay(t *testing.T) {
	sum := strings.Repeat("a", 64)
	topology, err := Load(os.DirFS("../.."), partnerConfig(sum))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(topology.Slots(), Slots) {
		t.Fatal("custom worker must run the single-relay profile", topology.Slots())
	}
	for _, slot := range []string{"w1", "w2"} {
		files := topology.Hosts[slot].Metadata.Files
		var node struct{ WorkerURL, WorkerSHA256 string }
		if err = json.Unmarshal([]byte(files["/etc/relais/node.json"].Content), &node); err != nil || node.WorkerURL != ArtifactURL || node.WorkerSHA256 != sum {
			t.Fatal("worker host lacks the pinned artifact", slot, err, node)
		}
		env := files["/etc/relais/node.env"].Content
		if !strings.Contains(env, "WORKER_AGENT="+partnerAgentName+"\n") || !strings.Contains(env, "RELAY_TWO_PRIVATE=\n") {
			t.Fatal("worker host lacks the agent or names a second relay", slot)
		}
	}
	// The release worker with echo keeps both relay hosts in the template.
	echo := fixtureConfig()
	echo.RelayTwo = true
	if _, err = Load(os.DirFS("../.."), echo); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"second-relay", func(c *Config) { c.RelayTwo = true }, "host-not-in-lean-profile"},
		{"url-without-digest", func(c *Config) { c.WorkerArtifactSHA256 = "" }, "invalid-worker-artifact-pair"},
		{"digest-without-url", func(c *Config) { c.WorkerArtifactURL = "" }, "invalid-worker-artifact-pair"},
		{"plain-http", func(c *Config) { c.WorkerArtifactURL = "http://" + ArtifactName + "/relais-worker" }, "invalid-release-pin"},
		{"short-digest", func(c *Config) { c.WorkerArtifactSHA256 = "abc" }, "invalid-release-pin"},
		{"agent-name", func(c *Config) { c.WorkerAgent = "bad agent" }, "invalid-release-pin"},
	} {
		c := partnerConfig(sum)
		row.mutate(&c)
		if _, err = Load(os.DirFS("../.."), c); err == nil || err.Error() != row.want {
			t.Fatalf("MUTATION %s: %v", row.name, err)
		}
	}
}

// artifactRunner confirms the artifact server's creation; bootRunner records it.
type artifactRunner struct{ Runner }

func (r artifactRunner) Run(ctx context.Context, c Command) CommandResult {
	result := r.Runner.Run(ctx, c)
	if c.Label == "artifacts" {
		result.Stdout = []byte(strings.Repeat("a", 64))
	}
	return result
}

func partnerDeployment(t *testing.T, artifact []byte, pinned string) (*Deployment, *bootRunner) {
	t.Helper()
	dir := t.TempDir()
	archive := filepath.Join(dir, "release.tar.gz")
	if err := os.WriteFile(archive, []byte("digest-bound archive fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(dir, "relais-worker")
	if err := os.WriteFile(worker, artifact, 0700); err != nil {
		t.Fatal(err)
	}
	config := partnerConfig(pinned)
	config.ArchiveSHA256, _ = fileHash(archive)
	topology, err := Load(os.DirFS("../.."), config)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := Layout([]int{2, 3, 8, 9}, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := &bootRunner{}
	d, err := NewDeployment(topology, filepath.Join(dir, "work"), archive, layout, artifactRunner{&serialBootRunner{runner: runner}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	d.WorkerArtifact = worker
	return d, runner
}

func TestPartnerBootServesOnlyThePinnedArtifact(t *testing.T) {
	artifact := []byte("partner worker executable")
	sum := sha256.Sum256(artifact)
	d, runner := partnerDeployment(t, artifact, hex.EncodeToString(sum[:]))
	if err := d.Boot(context.Background()); err != nil {
		t.Fatal(err)
	}
	served, firstBoot, hosts := -1, -1, 0
	for i, c := range runner.commands {
		joined := strings.Join(c.Args, " ")
		switch {
		case c.Label == "artifacts":
			served = i
			for _, want := range []string{"--ip " + ArtifactIP, filepath.Join(d.Work, "tls/artifacts") + ":/tls:ro", d.WorkerArtifact + ":/srv/artifact/relais-worker:ro", "('0.0.0.0', 443)", "--label " + containerOwnerKey + "=" + d.owner} {
				if !strings.Contains(joined, want) {
					t.Fatal("artifact server lacks", want)
				}
			}
		case strings.HasPrefix(c.Label, "host-"):
			hosts++
			if !strings.Contains(joined, "--add-host "+ArtifactName+":"+ArtifactIP) {
				t.Fatal("host cannot resolve the artifact server", c.Label)
			}
		case strings.HasPrefix(c.Label, "boot-") && firstBoot < 0:
			firstBoot = i
		}
	}
	if served < 0 || hosts != 4 || firstBoot < served {
		t.Fatal("artifact must be served before any template boot", served, firstBoot, hosts)
	}
	if _, err := os.Stat(filepath.Join(d.Work, "tls/artifacts/server.crt")); err != nil {
		t.Fatal(err)
	}

	for _, row := range []struct {
		name   string
		mutate func(*Deployment)
		want   string
	}{
		{"digest", func(d *Deployment) { d.Topology.Config.WorkerArtifactSHA256 = strings.Repeat("b", 64) }, "worker-artifact-digest-mismatch"},
		{"unserved-url", func(d *Deployment) { d.Topology.Config.WorkerArtifactURL = "https://example.com/relais-worker" }, "invalid-worker-artifact"},
		{"missing-file", func(d *Deployment) { d.WorkerArtifact = "" }, "invalid-worker-artifact"},
		{"relative-file", func(d *Deployment) { d.WorkerArtifact = "relais-worker" }, "invalid-worker-artifact"},
	} {
		d, runner := partnerDeployment(t, artifact, hex.EncodeToString(sum[:]))
		row.mutate(d)
		if err := d.Boot(context.Background()); err == nil || err.Error() != row.want || len(runner.commands) != 0 {
			t.Fatalf("MUTATION %s: %v after %d commands", row.name, err, len(runner.commands))
		}
	}
}

func writeArchive(t *testing.T, members map[string]string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "relais_0.5.0_linux_amd64.tar.gz")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	w := tar.NewWriter(gz)
	if err = w.WriteHeader(&tar.Header{Name: "relais_0.5.0_linux_amd64/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
		t.Fatal(err)
	}
	for member, body := range members {
		if err = w.WriteHeader(&tar.Header{Name: "relais_0.5.0_linux_amd64/" + member, Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err = errors.Join(w.Close(), gz.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestPartnerEvidenceRecordsInstalledIdentity(t *testing.T) {
	archive := writeArchive(t, map[string]string{"relais-relay": "relay", "relais-control": "control"})
	config := partnerConfig(strings.Repeat("A", 64))
	config.ArchiveSHA256, _ = fileHash(archive)
	topology, err := Load(os.DirFS("../.."), config)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewPartnerEvidence(topology, archive, ReleasePublished, strings.Repeat("c", 40), "external-module")
	if err != nil {
		t.Fatal(err)
	}
	if e.Release.Source != ReleasePublished || e.Store.Source != StoreLocal || e.Release.Binaries["relais-relay"] != hash([]byte("relay")) || len(e.Release.Binaries) != 2 || e.Agent.SHA256 != strings.Repeat("a", 64) ||
		e.Agent.Name != partnerAgentName || e.Topology.Relays != 1 || e.Template.SHA256 != topology.TemplateSHA256 || len(e.Store.Users) != 3 || e.Store.EngineVersion != "9.0" {
		t.Fatalf("incomplete evidence %+v", e)
	}
	out := filepath.Join(t.TempDir(), "evidence.json")
	if err = e.Save(out, topology.Secrets); err != nil {
		t.Fatal(err)
	}
	e.Cause = topology.Secrets["SignalToken"]
	if err = e.Save(out, topology.Secrets); err == nil || err.Error() != "private-partner-evidence" {
		t.Fatal("secret written to evidence", err)
	}
	stock := fixtureTopology(t)
	if _, err = NewPartnerEvidence(stock, archive, ReleaseBuiltCommit, "", ""); err == nil {
		t.Fatal("release echo worker accepted as a partner run")
	}
	if _, err = NewPartnerEvidence(topology, archive, "", "", ""); err == nil || err.Error() != "unknown-release-source" {
		t.Fatal("evidence without a release source", err)
	}
}

func passingPartner() PartnerEvidence {
	e := PartnerEvidence{Cleanup: true, Transport: &PartnerTransport{OfferAnswerExchanges: 1, ConnectedThroughout: true, ReturnedAudioPackets: 400, PlannedMoves: 2, Takeovers: 1}}
	for _, name := range PartnerSteps {
		e.Steps = append(e.Steps, PartnerStep{Name: name, Passed: true, ReturnedPackets: 5})
	}
	return e
}

func TestPartnerVerdictUsesExistingCustomAgentRules(t *testing.T) {
	e := passingPartner()
	if e.Evaluate(nil); !e.Passed || e.Cause != "" {
		t.Fatal("complete run refused", e.Cause)
	}
	for _, row := range []struct {
		name   string
		mutate func(*PartnerEvidence)
		err    error
		want   string
	}{
		{"step-failed", func(e *PartnerEvidence) { e.Steps[2].Passed, e.Steps[2].Cause = false, "takeover-unproven" }, nil, "worker-crash:takeover-unproven"},
		{"step-missing", func(e *PartnerEvidence) { e.Steps = e.Steps[:3] }, nil, "procedures-incomplete"},
		{"step-order", func(e *PartnerEvidence) { e.Steps[1], e.Steps[3] = e.Steps[3], e.Steps[1] }, nil, "procedures-incomplete"},
		{"run-error", func(*PartnerEvidence) {}, errors.New("container-step-failed:boot-w1"), "container-step-failed:boot-w1"},
		{"private-run-error", func(*PartnerEvidence) {}, errors.New("dial 10.42.0.1: refused"), "unclassified"},
		{"no-report", func(e *PartnerEvidence) { e.Transport = nil }, nil, "caller-report-missing"},
		{"second-offer", func(e *PartnerEvidence) { e.Transport.OfferAnswerExchanges = 2 }, nil, "caller-reconnected"},
		{"disconnected", func(e *PartnerEvidence) { e.Transport.ConnectedThroughout = false }, nil, "caller-reconnected"},
		{"renegotiated", func(e *PartnerEvidence) { e.Transport.Renegotiations = 1 }, nil, "caller-reconnected"},
		{"ice-restart", func(e *PartnerEvidence) { e.Transport.ICERestarts = 1 }, nil, "caller-reconnected"},
		{"decrypt", func(e *PartnerEvidence) { e.Transport.DecryptionFailures = 1 }, nil, "decryption-failures"},
		{"decrypt-after-resume", func(e *PartnerEvidence) { e.Transport.DecryptionFailuresAfterResume = 1 }, nil, "decryption-failures"},
		{"unmatched", func(e *PartnerEvidence) { e.Transport.UnmatchedPayloads = 1 }, nil, "unmatched-audio"},
		{"no-takeover", func(e *PartnerEvidence) { e.Transport.Takeovers = 0 }, nil, "moves-unaccounted"},
		{"one-move", func(e *PartnerEvidence) { e.Transport.PlannedMoves = 1 }, nil, "moves-unaccounted"},
		{"extra-move", func(e *PartnerEvidence) { e.Transport.PlannedMoves = 3 }, nil, "moves-unaccounted"},
		{"extra-takeover", func(e *PartnerEvidence) { e.Transport.Takeovers = 2 }, nil, "moves-unaccounted"},
		{"failed-move", func(e *PartnerEvidence) { e.Transport.FailedMoves = 1 }, nil, "moves-unaccounted"},
		{"cleanup", func(e *PartnerEvidence) { e.Cleanup = false }, nil, "cleanup-unconfirmed"},
	} {
		e := passingPartner()
		row.mutate(&e)
		if e.Evaluate(row.err); e.Passed || e.Cause != row.want {
			t.Fatalf("MUTATION %s: passed=%v cause=%s", row.name, e.Passed, e.Cause)
		}
	}
}

// TestContainerPartnerAgent is the runner-only partner lane (#665): the real
// template installs a partner's custom worker artifact on the single-relay
// profile, and a public caller proves answer, move, crash takeover and drain.
func TestContainerPartnerAgent(t *testing.T) {
	archive, artifact, output := os.Getenv("RELAIS_REHEARSAL_ARCHIVE"), os.Getenv("RELAIS_PARTNER_ARTIFACT"), os.Getenv("RELAIS_PARTNER_EVIDENCE")
	if testing.Short() || os.Getenv("RELAIS_REHEARSAL_CONTAINERS") != "1" || archive == "" || artifact == "" || output == "" {
		t.Skip("runner only: the operator rehearsal partner_agent dispatch supplies the archive, agent and evidence path")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("container rehearsal requires a Linux runner")
	}
	layout, err := DetectLayout(nil)
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Name: fmt.Sprintf("relais-partner-%d", os.Getpid()), Version: os.Getenv("RELAIS_REHEARSAL_VERSION"), Architecture: os.Getenv("RELAIS_REHEARSAL_ARCH"),
		ArchiveSHA256: os.Getenv("RELAIS_REHEARSAL_SHA256"), StorePort: 16379,
		WorkerArtifactURL: ArtifactURL, WorkerArtifactSHA256: os.Getenv("RELAIS_PARTNER_ARTIFACT_SHA256"), WorkerAgent: os.Getenv("RELAIS_PARTNER_AGENT")}
	topology, err := Load(os.DirFS("../.."), config)
	if err != nil {
		t.Fatal(err)
	}
	commit, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	if archive, err = filepath.Abs(archive); err != nil {
		t.Fatal(err)
	}
	build := os.Getenv("RELAIS_PARTNER_BUILD")
	if sdk := os.Getenv("RELAIS_PARTNER_SDK_COMMIT"); sdk != "" {
		build += ", SDK commit " + sdk
	}
	evidence, err := NewPartnerEvidence(topology, archive, os.Getenv("RELAIS_PARTNER_RELEASE_SOURCE"), strings.TrimSpace(string(commit)), build)
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDeployment(topology, filepath.Join(t.TempDir(), "topology"), archive, layout, LocalRunner{}, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	if d.WorkerArtifact, err = filepath.Abs(artifact); err != nil {
		t.Fatal(err)
	}
	var runErr error
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		closeErr := d.Close(ctx)
		evidence.Cleanup = closeErr == nil
		evidence.Evaluate(runErr)
		if x := evidence.Save(output, topology.Secrets); x != nil {
			t.Error(x)
		}
		if closeErr != nil {
			t.Error(closeErr)
		}
		if !evidence.Passed {
			t.Errorf("partner rehearsal failed: %s", evidence.Cause)
		}
	}()
	budget := 25 * time.Minute
	if deadline, ok := t.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-3*time.Minute)
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	evidence.Stage = "boot"
	if runErr = d.Boot(ctx); runErr != nil {
		return
	}
	evidence.Stage = "caller"
	evidence.Topology.Workers = []string{"worker-" + strings.ReplaceAll(topology.Hosts["w1"].IP, ".", "-"), "worker-" + strings.ReplaceAll(topology.Hosts["w2"].IP, ".", "-")}
	evidence.Steps, evidence.Transport, runErr = d.RehearsePartner(ctx)
	if evidence.Steps == nil {
		evidence.Steps = []PartnerStep{}
	}
	raw, _ := json.Marshal(evidence.Steps)
	t.Logf("partner steps %s", raw)
}

// The partner lane runs only on an explicit dispatch. It builds both inputs
// from the tested checkout, or in published mode downloads the v0.5.0 archive,
// checks it against checksums.txt and builds the agent on the v0.5.0 SDK. It
// cannot skip silently, never writes a release and always uploads its record
// and the agent bytes.
func TestPartnerWorkflowDispatchesBoundedLane(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/operator-rehearsal.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On struct {
			Dispatch struct {
				Inputs map[string]struct{ Type, Default any } `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If             string `yaml:"if"`
			RunsOn         string `yaml:"runs-on"`
			TimeoutMinutes int    `yaml:"timeout-minutes"`
			Steps          []struct {
				Name, Run, Uses, If string
				TimeoutMinutes      int  `yaml:"timeout-minutes"`
				ContinueOnError     bool `yaml:"continue-on-error"`
				Env                 map[string]string
				With                map[string]any
			}
		}
	}
	if err = yaml.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"partner_agent", "partner_published"} {
		if input := w.On.Dispatch.Inputs[name]; input.Type != "boolean" || input.Default != false {
			t.Fatal(name+" must be an opt-in boolean input", input)
		}
	}
	job, ok := w.Jobs["partner-agent"]
	if !ok || job.If != "github.event_name == 'workflow_dispatch' && inputs.partner_agent" || job.RunsOn != "ubuntu-24.04" || job.TimeoutMinutes != 40 {
		t.Fatal("partner lane must be a bounded dispatch-only hosted job")
	}
	const built, published = "${{ !inputs.partner_published }}", "${{ inputs.partner_published }}"
	archive, agent, release, sdk, proof, upload, bytes := false, false, false, false, false, false, false
	for _, s := range job.Steps {
		for _, text := range []string{s.Run, fmt.Sprint(s.Env)} {
			for _, banned := range []string{"secrets.", "github.token", "gh release", "git tag", "git push"} {
				// Boot still pulls and checks each image that the cache step missed.
				failsOpen := s.ContinueOnError && s.Uses != "./.github/actions/rehearsal-images"
				if strings.Contains(text, banned) || failsOpen {
					t.Fatal("partner lane uses a token, writes a release or fails open", s.Name)
				}
			}
		}
		switch {
		case strings.Contains(s.Run, `scripts/ci/build-rehearsal-archive.sh "$RUNNER_TEMP/partner"`):
			archive = s.If == built && s.TimeoutMinutes == 5
		case s.Run == `bash scripts/ci/build-partner-agent.sh "$RUNNER_TEMP/partner/agent"`:
			agent = archive && s.If == built && s.TimeoutMinutes == 5
		case strings.Contains(s.Run, "releases/download/v0.5.0"):
			release = s.If == published && s.TimeoutMinutes == 5 && strings.Contains(s.Run, "$base/checksums.txt") &&
				strings.Contains(s.Run, `$2 == "relais_0.5.0_linux_amd64.tar.gz"`) && strings.Contains(s.Run, "sha256sum --strict --check archive.sha256")
		case strings.Contains(s.Run, `scripts/ci/build-partner-agent.sh "$RUNNER_TEMP/partner/agent" "$sdk"`):
			sdk = release && s.If == published && s.TimeoutMinutes == 5 && strings.Contains(s.Run, "git archive v0.5.0 |")
		case strings.Contains(s.Run, "-run '^TestContainerPartnerAgent$'"):
			proof = agent && sdk && s.TimeoutMinutes == 22 && strings.Contains(s.Run, "-timeout 20m") && s.Env["RELAIS_REHEARSAL_CONTAINERS"] == "1" &&
				s.Env["RELAIS_REHEARSAL_VERSION"] == "0.5.0" && s.Env["RELAIS_PARTNER_AGENT"] == partnerAgentName &&
				s.Env["RELAIS_PARTNER_RELEASE_SOURCE"] == "${{ inputs.partner_published && '"+ReleasePublished+"' || '"+ReleaseBuiltCommit+"' }}" &&
				strings.Contains(s.Run, "RELAIS_PARTNER_ARTIFACT_SHA256=$(sha256sum") && strings.Contains(s.Run, "RELAIS_REHEARSAL_SHA256=$(sha256sum") &&
				strings.Contains(s.Run, `RELAIS_PARTNER_EVIDENCE="$PWD/runtime/partner-report/evidence.json"`)
		case strings.HasPrefix(s.Uses, "actions/upload-artifact@") && s.With["path"] == "runtime/partner-report/evidence.json":
			upload = proof && s.If == "always()"
		case strings.HasPrefix(s.Uses, "actions/upload-artifact@"):
			path, _ := s.With["path"].(string)
			bytes = upload && s.If == "always()" && strings.Contains(path, "/partner/agent/relais-worker\n") && strings.Contains(path, "/partner/agent/relais-worker.sha256\n")
		}
	}
	if !archive || !agent || !release || !sdk || !proof || !upload || !bytes {
		t.Fatal("partner lane steps", archive, agent, release, sdk, proof, upload, bytes)
	}
}

// A count that breaks a rule must be traceable to the caller's entries (#780).
func TestPartnerTransportListsMoves(t *testing.T) {
	r := &callharness.Report{Moves: []callharness.MoveReport{
		{Kind: "move", Start: 1200 * time.Millisecond, End: 1230 * time.Millisecond},
		{Kind: "takeover", Start: 5 * time.Second, End: 6277 * time.Millisecond, Lost: true, LossCause: "expired", Error: "dial tcp 10.0.0.1:24701"},
	}}
	got := partnerTransport(r)
	want := []PartnerMove{{Kind: "move", StartMS: 1200, EndMS: 1230}, {Kind: "takeover", StartMS: 5000, EndMS: 6277, Failed: true, LossCause: "expired"}}
	if !reflect.DeepEqual(got.Moves, want) || got.PlannedMoves != 1 || got.Takeovers != 1 || got.FailedMoves != 1 {
		t.Fatalf("transport %+v", got)
	}
	if empty := partnerTransport(&callharness.Report{}); empty.Moves == nil {
		t.Fatal("an empty move list must encode as [] so evidence shows it was recorded")
	}
}
