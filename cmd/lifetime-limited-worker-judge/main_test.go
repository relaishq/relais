package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Both artifacts are stored. The reference rows were calculated independently
// from the synthetic packet streams, cohort ranks and expected trial list.
func TestOfflineReplay(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		f, err := os.Open(filepath.Join("..", "..", "internal", "operatorevidence", "lifetimejudge", "testdata", name))
		require.NoError(t, err)
		defer f.Close()
		gz, err := gzip.NewReader(f)
		require.NoError(t, err)
		defer gz.Close()
		raw, err := io.ReadAll(gz)
		require.NoError(t, err)
		return raw
	}
	raw, expected := read("complete.json.gz"), read("complete.rows.json.gz")
	var pipeline, file bytes.Buffer
	require.NoError(t, run([]string{"-"}, bytes.NewReader(raw), &pipeline))
	require.JSONEq(t, string(expected), pipeline.String())
	path := filepath.Join(t.TempDir(), "evidence.json")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	require.NoError(t, run([]string{path}, nil, &file))
	require.Equal(t, pipeline.Bytes(), file.Bytes())
}

func TestInputErrorsDoNotEmitRows(t *testing.T) {
	for _, args := range [][]string{nil, {"-"}, {"missing-file"}} {
		var out bytes.Buffer
		require.Error(t, run(args, bytes.NewBufferString("{}"), &out))
		require.Empty(t, out.String())
	}
}
