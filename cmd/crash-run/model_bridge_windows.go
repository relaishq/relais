package main

import (
	"context"
	"time"

	"github.com/relaishq/relais/internal/clusterprocess"
	"github.com/relaishq/relais/internal/processidentity"
)

func modelBridgeDrill(context.Context, *clusterprocess.Manager, string, string, func(int) []string, int, time.Duration) error {
	return processidentity.ErrUnsupported
}
