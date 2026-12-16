package sessionstore

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/relaishq/relais/internal/redistestcluster"
	"github.com/stretchr/testify/require"
)

// The table is the slot audit for every process-store script and multi-key
// operation. Keys come from the same builders and slices as the production call.
// Pipelines batch independent commands and do not require a common slot.
func TestRedisScriptSlotSafety(t *testing.T) {
	redistestcluster.AuditScripts(t, "carrierUpdateLua", "sessionLua", "indexLua", "indexRefreshLua", "relayLeaseLua", "putRouteLua", "putSlotRouteLua", "relayAssignmentLua", "relayConfirmationLua", "clearInvalidRelayConfirmationLua", "deleteRouteLua", "storeClockLua", "sessionScript.Hash()", "componentCommitLua", "componentReadLua", "controlLeaseLua", "controlIntentLua", "wakeLua", "relayIdleLua", "usageAckLua")
	r := &Redis{prefix: "slot-test:"}
	require.NoError(t, r.ConfigureUsage(DefaultUsageWindow))
	redistestcluster.SameSlot(t, "{control}", r.controlKey(), r.usageKey())
	// The read branch returns before the assignment write touches the terminal receipt.
	relayRead, _, found := strings.Cut(relayAssignmentLua, "if v[1]~=ARGV[2]")
	require.True(t, found)
	// put_cleanup returns before the create reservation reads the cleanup and wake hashes.
	terminalCleanup, _, found := strings.Cut(controlLeaseLua, "  return {1}\n end\n local pending=")
	require.True(t, found, "audit must include the terminal cleanup branch")
	// Promotion skips the reservation-only cleanup and wake keys. Its last key is the usage hash.
	common, reservation, found := strings.Cut(controlLeaseLua, " if ARGV[8]=='1' then")
	require.True(t, found)
	_, decision, found := strings.Cut(reservation, " elseif reserved then")
	require.True(t, found)
	promotion := common + decision
	workerIdle, _, found := strings.Cut(wakeLua, "if op=='withdraw_idle' then")
	require.True(t, found, "audit must include the worker retirement CAS")
	idleAdmission, _, found := strings.Cut(wakeLua, "if op == 'public_answer' then")
	require.True(t, found, "idle proposal branch must precede the public answer branch")
	// Only the commit reads the relay retirement hash; a proposal never reaches it.
	beforeCommit, commitBranch, found := strings.Cut(idleAdmission, "if op=='commit_idle' then")
	require.True(t, found, "audit must include the idle commit")
	_, afterCommit, found := strings.Cut(commitBranch, "return {'ok','1'}\n  end")
	require.True(t, found, "idle commit branch must end before the proposal")
	idleProposal := beforeCommit + afterCommit
	_, memberIdle, found := strings.Cut(relayIdleLua, "local gate=")
	require.True(t, found, "member operations skip the control lease check")
	for _, id := range []string{"call", "{untrusted}", "~encoded", "", "a}b{c"} {
		keys := r.lifecycleKeys(id)
		operations := []struct {
			name, lua string
			keys      []string
		}{
			{"session transitions and recovery", sessionLua, keys},
			{"lease-checked wake and replay operations", wakeLua, r.wakeKeys("public_create", id)},
			{"wake create capacity and dispatch", wakeLua, r.wakeKeys("begin_create", id)},
			{"control authority and records", controlLeaseLua, []string{r.controlKey(), r.createRecordsKey(), r.liveKey(), r.cleanupRecordsKey(), r.controlKey() + ":wake", r.retirementKey()}},
			{"terminal cleanup records", terminalCleanup, []string{r.controlKey(), r.cleanupRecordsKey(), r.liveKey()}},
			{"profile terminal cleanup", terminalCleanup, []string{r.controlKey(), r.cleanupRecordsKey(), r.liveKey(), r.usageKey()}},
			{"usage delivery acknowledgement", usageAckLua, []string{r.usageKey()}},
			{"usage report", usageReadLua, []string{r.usageKey()}},
			{"profile membership decisions", promotion, []string{r.controlKey(), r.createRecordsKey(), r.liveKey(), r.usageKey()}},
			{"idle worker record", workerIdle, r.wakeKeys("worker_idle", id)},
			{"relay retirement", relayIdleLua, r.relayIdleKeys("complete")},
			{"prepare relay stop", relayIdleLua, r.relayIdleKeys("prepare")},
			{"relay member check", memberIdle, r.relayIdleKeys("check")},
			{"relay member receipt", memberIdle, r.relayIdleKeys("record")},
			{"idle proposal", idleProposal, r.wakeKeys("propose_idle", id)},
			{"idle commit", idleAdmission, r.wakeKeys("commit_idle", id)},
			{"control session intent", controlIntentLua, []string{r.intentKey(id)}},
			{"worker-index fenced EVALSHA check", sessionLua, keys},
			{"route-restore owner read", sessionLua, keys},
			{"sequence reservation (lease-only branch)", "", r.sessionKeys(id, "sequence")},
			{"legacy hot put", sessionLua, r.sessionKeys(id, "put")},
			{"component commit", componentCommitLua, r.componentKeys(id)},
			{"component tuple read", componentReadLua, r.componentKeys(id)},
			{"store clock", storeClockLua, r.sessionKeys(id, "clock")},
			{"route publish", putRouteLua, []string{keys[0], keys[4]}},
			{"slot route publish", putSlotRouteLua, []string{keys[0], keys[4]}},
			{"relay assignment read (lease only)", relayRead, keys[:1]},
			{"relay assignment CAS and terminal receipt", relayAssignmentLua, []string{keys[0], keys[5]}},
			{"relay confirmation read and CAS", relayConfirmationLua, keys[:1]},
			{"invalid relay confirmation clear", clearInvalidRelayConfirmationLua, keys[:1]},
			{"route compare-delete and scan cleanup", deleteRouteLua, []string{keys[4]}},
			{"route forget DEL", "", []string{keys[4]}},
			{"worker-index publish", indexLua, []string{r.indexKey(fixtureOwner("w12345"))}},
			{"worker-index refresh", indexRefreshLua, []string{r.indexKey(fixtureOwner("w12345"))}},
			{"relay tenure transitions", relayLeaseLua, []string{r.relayKey(id)}},
		}
		for _, operation := range operations {
			t.Run(id+"/"+operation.name, func(t *testing.T) {
				redistestcluster.SameSlot(t, operation.keys...)
				script := operation.lua
				if operation.name == "legacy hot put" {
					// The real script dispatches many operations. Only put's branch
					// executes on its two-key hot path; its common lease read uses KEYS[1].
					var found bool
					_, script, found = strings.Cut(script, "elseif op=='put' then")
					require.True(t, found, "audit must include the production put branch")
				}
				for _, match := range regexp.MustCompile(`KEYS\[\s*(\d+)\s*\]`).FindAllStringSubmatch(script, -1) {
					index, err := strconv.Atoi(match[1])
					require.NoError(t, err)
					require.LessOrEqual(t, index, len(operation.keys), "unaccounted script key")
				}
			})
		}
	}
}
