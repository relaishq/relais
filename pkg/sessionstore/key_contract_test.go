package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestRedisKeyContractGolden(t *testing.T) {
	r := &Redis{prefix: "fixture:"}
	entries := map[string]any{}
	for _, id := range []string{"call", "call{tag}", "~call", "", "雪"} {
		entries["session/"+id] = r.keys(id)
		entries["components/"+id] = r.componentKeys(id)
		entries["lifecycle/"+id] = r.lifecycleKeys(id)
		entries["carrier/"+id] = []string{r.keys(id)[5], "carrier"}
		entries["intent/"+id] = r.intentKey(id)
		entries["relay/"+id] = r.relayKey(id)
		for _, op := range []string{"clock", "sequence", "put", "inventory", "get"} {
			entries[op+"/"+id] = r.sessionKeys(id, op)
		}
	}
	entries["control"] = r.controlKey()
	entries["control_creates"] = r.createRecordsKey()
	entries["control_usage"] = r.usageKey()
	entries["usage_delivery_receipt"] = []string{r.usageKey(), usageReceiptField}
	entries["control_live"] = r.liveKey()
	entries["control_cleanups"] = r.cleanupRecordsKey()
	entries["idle_proposal"] = r.wakeKeys("propose_idle", "")
	entries["queue_retirement"] = r.wakeKeys("queue_retirement", "create:request")
	entries["retirement_dispatch"] = r.wakeKeys("dispatch", "create:request")
	entries["retirement_create_record"] = r.wakeKeys("create_record", "create:request")
	entries["relay_idle_prepare"] = r.relayIdleKeys("prepare")
	entries["relay_idle_check"] = r.relayIdleKeys("check")
	entries["relay_idle"] = r.relayIdleKeys("freeze")
	entries["relay_idle_member"] = r.relayIdleKeys("record")
	entries["worker_idle"] = r.wakeKeys("worker_idle", "worker")
	entries["wake"] = r.wakeKeys("reserve", "")
	entries["begin_create"] = r.wakeKeys("begin_create", "create:request")
	entries["public_create"] = r.wakeKeys("public_create", "create:request")
	if err := r.ConfigureUsage(DefaultUsageWindow); err != nil {
		t.Fatal(err)
	}
	entries["usage_public_create"] = r.wakeKeys("public_create", "create:request")
	entries["usage_finish_create"] = r.wakeKeys("finish_create", "create:request")
	capture := &epochKeyCapture{}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer func() { _ = client.Close() }()
	client.AddHook(capture)
	r.client = client
	if _, err := r.allocate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if capture.key == "" {
		t.Fatal("epoch key was not captured")
	}
	entries["epoch_allocator"] = capture.key
	for _, owner := range []OwnerID{{"worker", "first"}, {"worker", "second"}, {"a{tag}/雪", "a.b"}} {
		entries["owner/"+owner.Name+"/"+owner.Instance] = r.indexKey(owner)
	}
	checkContractGolden(t, fmt.Sprintf("testdata/key-contract-v%d.json", KeyContractVersion), entries, "RELAIS_UPDATE_KEY_GOLDEN")
}

func checkContractGolden(t *testing.T, path string, value any, update string) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if os.Getenv(update) == "1" {
		if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(old) != string(data) {
		t.Fatalf("contract fixture drift: bump the contract version and generate the versioned golden with %s=1", update)
	}
}

// Capture the actual INCR argument without dialing a Redis endpoint.
type epochKeyCapture struct{ key string }

func (*epochKeyCapture) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("key fixture must never dial")
	}
}
func (h *epochKeyCapture) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		if cmd.Name() != "incr" || len(cmd.Args()) != 2 {
			return errors.New("unexpected fixture command")
		}
		h.key = fmt.Sprint(cmd.Args()[1])
		cmd.(*redis.IntCmd).SetVal(1)
		return nil
	}
}
func (*epochKeyCapture) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(context.Context, []redis.Cmder) error { return errors.New("unexpected fixture pipeline") }
}
