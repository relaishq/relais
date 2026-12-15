package vp8decode

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// vectorsEnv names the directory that `make test-vp8decode` downloads the
// libvpx vp80-00-comprehensive vectors into.
const vectorsEnv = "RELAIS_VP8_VECTORS"

// TestConformanceVectors is the ADR 0019 decoder gate: every libvpx
// vp80-00-comprehensive vector must decode to its published per-frame MD5s.
// Each file is checked against the committed SHA-256 manifest first. A
// corrupted copy of the first vector is the known-bad control.
func TestConformanceVectors(t *testing.T) {
	dir := os.Getenv(vectorsEnv)
	if dir == "" {
		t.Skipf("set %s to the vector directory (make test-vp8decode downloads it)", vectorsEnv)
	}
	files := readPinnedFiles(t, dir)
	vectors := 0
	for name, data := range files {
		if !strings.HasSuffix(name, ".ivf") {
			continue
		}
		vectors++
		md5s, ok := files[name+".md5"]
		if !ok {
			t.Fatalf("%s has no .md5 file in the manifest", name)
		}
		frames := parseIVF(t, data)
		want := parseVectorMD5(t, md5s)
		if err := checkPictures(frames, want); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if name == "vp80-00-comprehensive-001.ivf" {
			bad := cloneFrames(frames)
			bad[0][len(bad[0])/2] ^= 0xff
			if err := checkPictures(bad, want); err == nil {
				t.Errorf("%s with one flipped keyframe byte passed the MD5 check", name)
			}
		}
	}
	if vectors != 18 {
		t.Fatalf("manifest lists %d vectors, want 18", vectors)
	}
}

// readPinnedFiles reads every file in the manifest from dir and checks its
// SHA-256.
func readPinnedFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	manifest, err := os.Open("testdata/vp80-00-comprehensive.sha256")
	if err != nil {
		t.Fatal(err)
	}
	defer manifest.Close()
	files := map[string][]byte{}
	scanner := bufio.NewScanner(manifest)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		wantSum, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("manifest line %q", line)
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != wantSum {
			t.Fatalf("%s: SHA-256 %s, want %s", name, got, wantSum)
		}
		files[name] = data
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return files
}

// parseVectorMD5 reads lines like
// "83c7…e8c8  vp80-00-comprehensive-001-176x144-0001.i420".
func parseVectorMD5(t *testing.T, data []byte) []wantPicture {
	t.Helper()
	var want []wantPicture
	for line := range strings.Lines(string(data)) {
		sum, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
		if !ok {
			t.Fatalf("md5 line %q", line)
		}
		parts := strings.Split(name, "-")
		w := wantPicture{sum: sum}
		if len(parts) < 2 {
			t.Fatalf("md5 line %q has no size", line)
		}
		if _, err := fmt.Sscanf(parts[len(parts)-2], "%dx%d", &w.width, &w.height); err != nil {
			t.Fatalf("md5 line %q: %v", line, err)
		}
		want = append(want, w)
	}
	return want
}

func cloneFrames(frames [][]byte) [][]byte {
	out := make([][]byte, len(frames))
	for i, frame := range frames {
		out[i] = bytes.Clone(frame)
	}
	return out
}
