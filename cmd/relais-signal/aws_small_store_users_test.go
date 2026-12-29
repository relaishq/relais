package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/relaishq/relais/pkg/framecache"
	"github.com/relaishq/relais/pkg/sessionstore"
	"github.com/relaishq/relais/pkg/storage"
	"github.com/stretchr/testify/require"
)

const smallStorePrefix = "relais:small:"

// smallStoreUsers reads the access rules that deploy/aws-small gives each
// program, for another store prefix.
func smallStoreUsers(t *testing.T, prefix string) map[string][]string {
	t.Helper()
	config, err := os.ReadFile("../../deploy/aws-small/boot/store.conf")
	require.NoError(t, err)
	users := map[string][]string{}
	for line := range strings.Lines(string(config)) {
		// user NAME on #@NAME@ RULES
		fields := strings.Fields(strings.ReplaceAll(line, smallStorePrefix, prefix))
		if len(fields) < 5 || fields[0] != "user" {
			continue
		}
		require.Equal(t, []string{"on", "#@" + fields[1] + "@"}, fields[2:4])
		var rules []string
		selector := false
		for _, field := range fields[4:] {
			// ACL SETUSER takes a whole selector as one argument.
			if selector {
				rules[len(rules)-1] += " " + field
			} else {
				rules = append(rules, field)
			}
			selector = (selector || strings.HasPrefix(field, "(")) && !strings.HasSuffix(field, ")")
		}
		users[fields[1]] = rules
	}
	return users
}

// Every program of the two-host layout runs with its own store user of the small
// AWS template: a cold call, an idle stop, a new boot, a power loss during a call
// and the recovery after it. The store refuses no command of any program, and it
// refuses each program what only another one needs.
func TestSmallAWSTemplateStoreUsers(t *testing.T) {
	var users map[string][]string
	d := startTwoHostsAs(t, func(prefix string) map[string][]string {
		users = smallStoreUsers(t, prefix)
		return users
	})
	require.Len(t, users, 6)
	// The store has room for few entries, and this test must see its own.
	require.NoError(t, d.admin.Do(d.ctx, "ACL", "LOG", "RESET").Err())
	call, _ := d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(20 * time.Second)
	d.requireMachine(machineOff, d.linger+10*time.Second)
	lost, _ := d.call()
	require.NoError(t, lost.SendMedia(d.ctx, 300*time.Millisecond))
	d.stopMachine(syscall.SIGKILL)
	d.requireMachine(machineOn, 10*time.Second)
	call, _ = d.call()
	requireOwnMedia(t, d.ctx, call)
	d.commit(60 * time.Second)
	d.requireMachine(machineOff, d.linger+10*time.Second)
	// These calls have no video, so use its frame cache as both programs do.
	frame := framecache.Frame{Track: framecache.Track{Kind: "video", SSRC: 1}, Keyframe: true, Packets: []framecache.Packet{{Marker: true, Payload: []byte{1}}}}
	cache := func(user string) *framecache.Redis {
		c, err := framecache.NewRedis(d.ctx, storage.RedisConfig{Addr: d.addr, Username: d.storeUser(user), Password: d.password, Prefix: d.prefix}, make([]byte, 32), framecache.Limits{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	worker := cache("worker")
	require.NoError(t, worker.Append(d.ctx, "video", frame))
	frames, err := worker.Current(d.ctx, "video", frame.Track)
	require.NoError(t, err)
	require.Len(t, frames, 1)
	require.NoError(t, worker.DeleteSession(d.ctx, "video"))
	require.NoError(t, cache("control").DeleteSessionIf(d.ctx, "video", func() (bool, error) { return true, nil }))
	// A restarted store has no scripts. A takeover is then the first to need one.
	sessions := func(user string) *sessionstore.Redis {
		c, err := sessionstore.NewRedis(d.ctx, storage.RedisConfig{Addr: d.addr, Username: d.storeUser(user), Password: d.password, Prefix: d.prefix}, make([]byte, 32))
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	owner, takeover := sessions("worker"), sessions("control")
	dead := sessionstore.OwnerID{Name: "dead", Instance: "x"}
	lease, err := owner.Claim(d.ctx, "cold-scripts", dead, time.Minute)
	require.NoError(t, err)
	require.NoError(t, d.admin.ScriptFlush(d.ctx).Err())
	leases, err := takeover.ListByWorker(d.ctx, dead)
	require.NoError(t, err)
	require.Len(t, leases, 1)
	require.NoError(t, owner.Release(d.ctx, lease))
	require.Empty(t, d.refusedCommands())

	control := d.prefix + "control:{control}"
	forbidden := map[string][][]any{
		"control":    {{"get", "two-hosts-other"}, {"flushall"}, {"config", "set", "appendonly", "no"}, {"acl", "list"}},
		"worker":     {{"hset", control, "holder", "x"}, {"hset", control + ":wake", "generation", "x"}, {"hget", d.prefix + "relay:{relay:ZGVmYXVsdA}", "epoch"}, {"info"}},
		"relay":      {{"get", d.prefix + "state:{sess:x}"}, {"hset", control, "holder", "x"}, {"hset", control + ":wake", "generation", "x"}, {"get", d.prefix + "frames:{sess:x}"}},
		"relay-stop": {{"hgetall", control + ":live"}, {"hgetall", control + ":cleanups"}, {"hset", control + ":wake", "generation", "x"}, {"hset", control, "holder", "x"}, {"get", d.prefix + "state:{sess:x}"}},
		"idle-host":  {{"hset", control + ":wake", "generation", "x"}, {"hmget", control, "holder"}, {"eval", "return 1", 0}},
		"wake":       {{"hget", control, "holder"}, {"hget", control + ":creates", "x"}, {"get", d.prefix + "state:{sess:x}"}},
	}
	for name := range users {
		require.NotEmpty(t, forbidden[name], name)
		for _, command := range forbidden[name] {
			answer, err := d.admin.Do(d.ctx, append([]any{"ACL", "DRYRUN", d.storeUser(name)}, command...)...).Text()
			require.NoError(t, err, "%s %v", name, command)
			require.Contains(t, answer, "no permissions", "%s may %v", name, command)
		}
	}
}

// refusedCommands lists what the store refused to this deployment's users.
func (d *twoHosts) refusedCommands() []string {
	d.t.Helper()
	entries, err := d.admin.Do(d.ctx, "ACL", "LOG", 128).Slice()
	require.NoError(d.t, err)
	var refused []string
	for _, entry := range entries {
		fields := asMap(entry)
		if strings.HasSuffix(fmt.Sprint(fields["username"]), d.storeUser("")) {
			refused = append(refused, fmt.Sprint(fields["username"], " ", fields["reason"], " ", fields["object"]))
		}
	}
	return refused
}

// asMap reads one ACL LOG entry of either protocol version.
func asMap(entry any) map[string]any {
	out := map[string]any{}
	switch entry := entry.(type) {
	case map[any]any:
		for key, value := range entry {
			out[fmt.Sprint(key)] = value
		}
	case []any:
		for i := 0; i+1 < len(entry); i += 2 {
			out[fmt.Sprint(entry[i])] = entry[i+1]
		}
	}
	return out
}
