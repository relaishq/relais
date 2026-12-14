package workerlink_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"testing"

	"github.com/relaishq/relais/internal/workerlink"
	"github.com/relaishq/relais/pkg/controlplane"
	"github.com/relaishq/relais/pkg/mediaworker"
	"github.com/relaishq/relais/pkg/sessionstore"
)

func TestLinkContractGolden(t *testing.T) {
	entries := map[string]string{}
	for _, m := range []workerlink.Message{
		{Kind: "request", ID: 7, Timeout: 123456789, Method: "POST", Path: "/sessions/call/export", Epoch: 9},
		{Kind: "reply", ID: 7, Status: 200, Body: []byte(`{"state":"AQID"}`)},
		{Kind: "request", ID: 8, Timeout: 123456789, Method: "POST", Path: "/resume", Body: []byte("chunk"), More: true},
		{Kind: "request", ID: 11, Timeout: 123456789, Method: "POST", Path: "/leg-address", Body: []byte(`{"address":"192.0.2.2:17001"}`)},
		{Kind: "request", ID: 12, Timeout: 123456789, Method: "POST", Path: "/leg-ready", Body: []byte(`{"address":"192.0.2.2:17001"}`)},
		{Kind: "request", ID: 13, Method: "POST", Path: "/leg-bind", Body: []byte(`{"token":"00112233445566778899aabbccddeeff","owner":{"name":"alice","instance":"dial-out:instance"}}`)},
		{Kind: "ping"},
		{Kind: "reply", ID: 9, Error: "not_applied"},
		{Kind: "reply", ID: 10, Error: "uncertain"},
	} {
		var b bytes.Buffer
		if err := workerlink.Write(&b, m); err != nil {
			t.Fatal(err)
		}
		entries[fmt.Sprintf("%s/%d", m.Kind, m.ID)] = hex.EncodeToString(b.Bytes())
		got, err := workerlink.Read(&b)
		if err != nil || got.Kind != m.Kind || got.ID != m.ID || !bytes.Equal(got.Body, m.Body) {
			t.Fatal("link reader/writer disagreement")
		}
	}

	for kind, value := range map[string]any{
		"hello":   controlplane.LinkHello{Instance: "dial-out:instance", Sequence: 2, Release: "0.0.0-test", Contract: workerlink.ContractVersion, DeathCycle: 3, Status: mediaworker.WorkerStatus{CarrierCapable: true, CarrierWorkerAge: 123456789, Instance: "dial-out:instance", InventoryKnown: true, Inventory: []mediaworker.InstalledSession{{ID: "call", Carrier: &mediaworker.CarrierInventory{CarrierAllocation: sessionstore.CarrierAllocation{Nonce: "nonce", Public: netip.MustParseAddrPort("192.0.2.1:17001"), Private: netip.MustParseAddrPort("127.0.0.1:17002"), SlotEpoch: 1}, AnswerCommitted: true, Nominated: true, WorkerAge: 123456789}, Epoch: 9, Owner: sessionstore.OwnerID{Name: "alice", Instance: "dial-out:instance"}}}}},
		"welcome": controlplane.LinkWelcome{Token: "00112233445566778899aabbccddeeff", DeathCycle: 3},
		"address": controlplane.LinkAddress{Address: netip.MustParseAddrPort("192.0.2.1:17001")},
		"ready":   controlplane.LinkReady{Address: netip.MustParseAddrPort("192.0.2.1:17001"), Activate: true},
	} {
		var b bytes.Buffer
		if err := workerlink.WriteValue(&b, kind, value); err != nil {
			t.Fatal(err)
		}
		entries[kind] = hex.EncodeToString(b.Bytes())
	}
	var gone bytes.Buffer
	if err := workerlink.WriteValue(&gone, "welcome", controlplane.LinkWelcome{FunctionGone: true}); err != nil {
		t.Fatal(err)
	}
	entries["function_gone"] = hex.EncodeToString(gone.Bytes())
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	path := fmt.Sprintf("testdata/contract-v%d.json", workerlink.ContractVersion)
	if os.Getenv("RELAIS_UPDATE_LINK_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(old, data) {
		t.Fatal("link contract drift: bump ContractVersion and generate a new golden")
	}
}
