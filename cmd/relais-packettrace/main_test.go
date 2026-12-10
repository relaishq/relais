package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/relaishq/relais/internal/packettrace"
	"github.com/stretchr/testify/require"
)

func TestOfflineCommandPreservesUnlocalizedLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.json.gz")
	f, err := os.Create(path)
	require.NoError(t, err)
	j := packettrace.NewJournal()
	j.RecordDelivery(packettrace.Delivery{Call: 3, Settled: 10, Lost: 1, LostAt: []int64{1000}})
	require.NoError(t, j.Archive().Write(f))
	require.NoError(t, f.Close())
	var output bytes.Buffer
	require.NoError(t, run([]string{"analyze", path}, &output))
	var calls []packettrace.CallSummary
	require.NoError(t, json.Unmarshal(output.Bytes(), &calls))
	require.Len(t, calls, 1)
	require.Equal(t, 10, calls[0].Settled)
	require.True(t, calls[0].Incomplete)
	require.Equal(t, "unlocalized", calls[0].Findings[0].Result)
}

func TestCollectCommandCannotCreateSpool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spool")
	var out bytes.Buffer
	require.Error(t, run([]string{"collect", "-source", "2", "-output", path}, &out))
	require.NoFileExists(t, path)
	require.Empty(t, out.Bytes())
}

func TestOfflineCommandReportsOpenTailBesideLocalizedLoss(t *testing.T) {
	path := filepath.Join("..", "..", "internal", "packettrace", "testdata", "retired-no-final.json.gz")
	var output bytes.Buffer
	require.NoError(t, run([]string{"analyze", path}, &output))
	var calls []packettrace.CallSummary
	require.NoError(t, json.Unmarshal(output.Bytes(), &calls))
	require.Len(t, calls, 1)
	require.Equal(t, 1, calls[0].Localized)
	require.Equal(t, []packettrace.Tail{{Source: packettrace.WorkerOne}}, calls[0].UncoveredTails)
}
