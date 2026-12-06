package activation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/stretchr/testify/require"
)

type readGeneration func(context.Context) (string, error)

func (read readGeneration) DesiredGeneration(ctx context.Context) (string, error) { return read(ctx) }

func TestSupervisorRechecksDemandAfterUnknownReadsAndLostStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var reads int
		store := readGeneration(func(context.Context) (string, error) {
			reads++
			switch reads {
			case 1, 5:
				return "", nil
			case 2:
				return "stale", errors.New("store unavailable")
			case 3, 4:
				return "desired", nil
			default:
				return "successor", nil
			}
		})
		wake := make(chan struct{}, 1)
		starts := make(chan string, 5)
		go supervise(ctx, store, driverFunc(func(_ context.Context, generation string) error {
			starts <- generation
			return errors.New("start reply lost")
		}), wake)
		for i, count := range []int{0, 0, 1, 2, 2, 3} {
			if i == 5 {
				// The last read found no desired generation. It should stay
				// asleep until a new local request even after several ticks.
				time.Sleep(5 * time.Second)
				synctest.Wait()
				require.Len(t, starts, 2)
			}
			if i == 1 || i == 5 {
				wake <- struct{}{}
			} else if i > 0 {
				time.Sleep(time.Second)
			}
			synctest.Wait()
			require.Len(t, starts, count)
		}
		require.Equal(t, "desired", <-starts)
		require.Equal(t, "desired", <-starts)
		require.Equal(t, "successor", <-starts)
	})
}

func TestSupervisorIdleStoreTraffic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var reads atomic.Int32
		store := readGeneration(func(context.Context) (string, error) {
			reads.Add(1)
			return "", nil
		})
		go supervise(ctx, store, driverFunc(func(context.Context, string) error {
			t.Error("unexpected launch while idle")
			return nil
		}), nil)
		synctest.Wait()
		require.EqualValues(t, 1, reads.Load())
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, reads.Load(), "no commands during idle")
	})
}

// A lost reserve reply still wakes local supervision. Delay the startup read's
// empty result across the reservation to exercise the idle-notification race.
type lostWakeReply struct {
	*sessionstore.Memory
	readStarted chan struct{}
	returnEmpty chan struct{}
}

func (s *lostWakeReply) DesiredGeneration(ctx context.Context) (string, error) {
	select {
	case <-s.readStarted:
		return s.Memory.DesiredGeneration(ctx)
	default:
		close(s.readStarted)
		select {
		case <-s.returnEmpty:
			return "", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (s *lostWakeReply) ReserveWake(ctx context.Context, req sessionstore.WakeRequest, ttl time.Duration) (sessionstore.WakeReservation, error) {
	res, err := s.Memory.ReserveWake(ctx, req, ttl)
	return res, errors.Join(err, sessionstore.ErrTransient)
}

func TestLocalWakeRacingEmptyReadRecoversLostReservationReply(t *testing.T) {
	s := &lostWakeReply{sessionstore.NewMemory(), make(chan struct{}), make(chan struct{})}
	starts := make(chan string, 1)
	handler, stop := SupervisedHandler(t.Context(), s, driverFunc(func(ctx context.Context, generation string) error {
		select {
		case starts <- generation:
		case <-ctx.Done():
		}
		return nil
	}))
	defer stop()
	<-s.readStarted
	body, err := json.Marshal(Request{Request: sessionstore.WakeRequest{ID: mediaworker.NewCreateKey()}, Deadline: time.Now().Add(time.Second)})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/private/wake", bytes.NewReader(body)))
	require.GreaterOrEqual(t, w.Code, 400)
	close(s.returnEmpty)
	expected, err := s.Memory.DesiredGeneration(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, expected)
	select {
	case generation := <-starts:
		require.Equal(t, expected, generation)
	case <-time.After(3 * time.Second):
		t.Fatal("lost the only wake notification")
	}
}

func TestSupervisorFailureDiagnostics(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 7")
	var exit *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exit)
	exit.Stderr = []byte("line\n" + strings.Repeat("x", 1019) + "truncated")
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		reads := 0
		store := readGeneration(func(context.Context) (string, error) {
			reads++
			if reads == 1 {
				return "", errors.Join(sessionstore.ErrTransient, errors.New("secret credential"))
			}
			return "desired", nil
		})
		go supervise(ctx, store, driverFunc(func(context.Context, string) error { return exit }), nil)
		time.Sleep(2 * time.Second)
		synctest.Wait()
	})
	require.Contains(t, logs.String(), "store read failed: kind=transient")
	require.NotContains(t, logs.String(), "secret credential")
	require.Contains(t, logs.String(), `activation supervisor driver failed: exit_status=7 stderr="line\n`+strings.Repeat("x", 1019)+`"`)
	require.NotContains(t, logs.String(), "truncated")
	require.Equal(t, 1, strings.Count(logs.String(), "driver failed"))
}
