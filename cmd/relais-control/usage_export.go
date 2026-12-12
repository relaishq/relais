package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

const usageSendTimeout = 5 * time.Second

func validateUsageSink(sink string, profile bool) error {
	if sink == "" {
		return nil
	}
	if !profile {
		return errors.New("-usage-sink requires -scale-to-zero-store")
	}
	u, err := url.Parse(sink)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("-usage-sink requires an HTTP(S) URL without credentials, query or fragment")
	}
	return nil
}

// Each control process runs at most one pass, and only after the same readiness
// check used by admission. Reporting has no activation or authority operation.
func runUsageOnWake(ctx context.Context, ready func() bool, export func(context.Context) error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if ready() {
			if err := export(ctx); err != nil && ctx.Err() == nil {
				log.Printf("usage delivery deferred until next wake: %v", err)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func exportUsage(ctx context.Context, store sessionstore.UsageDeliveryStore, sink string, durable bool, client *http.Client) error {
	batches, err := store.PendingUsage(ctx, durable)
	if err != nil {
		return err
	}
	for _, b := range batches {
		data, err := json.Marshal(b)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sink, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			var transportErr *url.Error
			if errors.As(err, &transportErr) {
				return transportErr.Err
			}
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("usage sink returned HTTP %d", resp.StatusCode)
		}
		if err := store.AcknowledgeUsage(ctx, b); err != nil {
			return err
		}
	}
	return nil
}
