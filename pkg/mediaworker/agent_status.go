package mediaworker

import (
	"encoding/json"
	"time"

	legacy "github.com/relaishq/relais/pkg/agent"
	agent "github.com/relaishq/relais/pkg/agent/v2"
)

// AgentSessionStatus is opt-in private diagnostic metadata. Reading it never
// calls the app, serializes move-only audio, or starts store I/O.
type AgentSessionStatus struct {
	SideEffectLaunches uint64           `json:"side_effect_launches"`
	LastTaskLaunch     *AgentTaskLaunch `json:"last_task_launch,omitempty"`
	// PendingBytes includes actual host move reservations and bookkeeping, not wire bytes.
	PendingBytes    int64             `json:"pending_bytes"`
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	State           legacy.State      `json:"state"`
	App             json.RawMessage   `json:"app,omitempty"`
	HistoryBytes    int               `json:"history_bytes"`
	Progress        legacy.Progress   `json:"progress"`
	RecordingBytes  int               `json:"recording_bytes"`
	RequestBytes    int               `json:"request_bytes"`
	PlaybackBytes   int               `json:"playback_bytes"`
	PlaybackPackets int               `json:"playback_packets"`
	Tasks           []AgentTaskStatus `json:"tasks,omitempty"`
	CheckpointKnown bool              `json:"checkpoint_known"`
	CheckpointAgeMS float64           `json:"checkpoint_age_ms"`
	SnapshotAgeMS   float64           `json:"snapshot_age_ms"`
	// Model is set for a model-bridge call (ADR 0021): internal codes only.
	Model *ModelBridgeStatus `json:"model,omitempty"`
}

// AgentTaskLaunch is copied at the handler launch boundary. The witness checks
// the acknowledged pair independently of the actor's cached grant decision.
// It contains no request or result payload and is never persisted or moved.
type AgentTaskLaunch struct {
	ID           agent.TaskID `json:"id"`
	Step         string       `json:"step"`
	At           time.Time    `json:"at"`
	StoreAt      time.Time    `json:"store_at"`
	Deadline     time.Time    `json:"deadline"`
	CheckpointAt time.Time    `json:"checkpoint_at"`
	Checkpointed bool         `json:"checkpointed"`
}
type AgentTaskStatus struct {
	Step      string        `json:"step"`
	Final     bool          `json:"final"`
	Outcome   agent.Outcome `json:"outcome"`
	ID        agent.TaskID  `json:"id"`
	Turn      agent.Turn    `json:"turn"`
	Phase     string        `json:"phase"`
	Cursor    uint64        `json:"cursor"`
	Published uint64        `json:"published"`
}

func (w *Worker) agentSessionStatus(id string) (*AgentSessionStatus, error) {
	s := w.session(id)
	if s == nil {
		return nil, ErrUnknownSession
	}
	s.unit.moveMu.Lock()
	pendingBytes := s.unit.moveReserved
	s.unit.moveMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	pair := s.unit.agentState
	s.projectModelInputLocked(&pair)
	progress := s.unit.checkpoint.progress(checkpointProgressRequest{})
	status := &AgentSessionStatus{PendingBytes: pendingBytes, ID: id, State: legacy.State{Version: pair.State.Version, Bytes: append([]byte(nil), pair.State.Bytes...)}, Progress: pair.Progress, CheckpointKnown: progress.known}
	status.HistoryBytes = len(pair.History)
	status.Model = s.modelStatusLocked()
	status.SideEffectLaunches = s.unit.sideEffectLaunches
	if s.unit.lastTaskLaunch != nil {
		copy := *s.unit.lastTaskLaunch
		status.LastTaskLaunch = &copy
	}
	if json.Valid(pair.State.Bytes) {
		status.App = append(json.RawMessage(nil), pair.State.Bytes...)
	}
	if !progress.at.IsZero() {
		status.CheckpointAgeMS = float64(max(0, time.Since(progress.at))) / float64(time.Millisecond)
	}
	// CapturedAt and storeClock share the store's wall clock. Extrapolate with
	// local elapsed time and clamp if the store clock stepped backwards.
	if now, ok := s.unit.storeNow(); ok && !progress.observations.CapturedAt.IsZero() {
		status.SnapshotAgeMS = float64(max(0, now.Sub(progress.observations.CapturedAt))) / float64(time.Millisecond)
	}
	if v2 := pair.V2; v2 != nil {
		status.Name = v2.Name
		status.RecordingBytes = v2.MoveOnlyLength
		status.PlaybackBytes = v2.Playback.Length
		status.PlaybackPackets = v2.Playback.Pending
		for _, task := range v2.Tasks {
			status.RequestBytes += task.RequestLength
			status.Tasks = append(status.Tasks, AgentTaskStatus{Step: task.Step, Final: task.Final, Outcome: task.Terminal, ID: task.ID, Turn: task.Turn, Phase: task.Phase, Cursor: task.Cursor, Published: task.Published})
		}
	}
	return status, nil
}
