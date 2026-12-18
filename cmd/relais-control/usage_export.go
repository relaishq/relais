package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/relaishq/relais/pkg/sessionstore"
)

const (
	usageSendTimeout  = 5 * time.Second
	usagePassInterval = time.Minute
)

func newUsageClient() *http.Client {
	return &http.Client{Timeout: usageSendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func validateUsageSink(sink string, profile bool) error {
	if sink == "" {
		return nil
	}
	if !profile {
		return errors.New("-usage-sink requires -scale-to-zero-store")
	}
	return validateEndpoint("-usage-sink", sink)
}

// validateEndpoint accepts HTTPS, or HTTP on loopback, without credentials,
// query or fragment, so the URL itself carries no secret.
func validateEndpoint(name, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return fmt.Errorf("%s requires an HTTP(S) URL without credentials, query or fragment", name)
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		ip, _ := netip.ParseAddr(host)
		if !strings.EqualFold(host, "localhost") && !ip.IsLoopback() {
			return fmt.Errorf("%s requires HTTPS outside loopback", name)
		}
	}
	return nil
}

// The exporter lives inside an awake control process and has no activation path.
func runUsageOnWake(ctx context.Context, ready func() bool, export func(context.Context) (bool, error)) {
	for ctx.Err() == nil {
		delay := 50 * time.Millisecond
		if ready() {
			full, err := export(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("usage delivery deferred: %v", err)
			}
			if full && err == nil {
				continue
			}
			delay = usagePassInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func exportUsage(ctx context.Context, store sessionstore.UsageDeliveryStore, sink string, durable bool, client *http.Client) (bool, error) {
	batches, err := store.PendingUsage(ctx, durable)
	if err != nil {
		return false, err
	}
	for _, b := range batches {
		data, err := json.Marshal(b)
		if err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sink, bytes.NewReader(data))
		if err != nil {
			return false, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			var transportErr *url.Error
			if errors.As(err, &transportErr) {
				// Unwrap url.Error to keep the sink URL out of logs.
				return false, transportErr.Err
			}
			return false, err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return false, fmt.Errorf("usage sink returned HTTP %d", resp.StatusCode)
		}
		if err := store.AcknowledgeUsage(ctx, b); err != nil {
			return false, err
		}
	}
	return len(batches) == sessionstore.UsageBatchesPerPass, nil
}
