package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"time"

	"github.com/relaishq/relais/internal/activation"
	"github.com/relaishq/relais/pkg/controlplane"
)

var functionUnit = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}@$`)

// functionUnitStart bounds one request to systemd, which only queues the start.
const functionUnitStart = 2 * time.Second

// unitInvoker starts each function as an instance of a systemd template unit. It
// holds the unit's name up to the instance. systemd owns the process, so it
// outlives control, and starting an active instance again does nothing. The unit
// owns the settings and the lifetime. The function counts its lifetime from its
// own start and reports that age, which control uses for its limits.
type unitInvoker string

func (u unitInvoker) Invoke(ctx context.Context, in controlplane.FunctionInvocation) error {
	ctx, cancel := context.WithTimeout(ctx, functionUnitStart)
	defer cancel()
	// The launcher's names have only characters that are safe in a unit name.
	err := activation.StartUnits(ctx, string(u)+in.Name+".service")
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		log.Printf("function unit start failed: %v", err)
		return err // systemctl did not run
	}
	log.Printf("function unit start failed: exit_status=%d stderr=%q", exit.ExitCode(), exit.Stderr[:min(len(exit.Stderr), 1024)])
	if activation.StartRefused(err) {
		return err
	}
	return fmt.Errorf("%w: %w", controlplane.ErrFunctionInvokeUnknown, err)
}
