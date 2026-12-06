package framecache

import (
	"regexp"
	"testing"

	"github.com/relaishq/relais/internal/redistestcluster"
	"github.com/stretchr/testify/require"
)

func TestRedisFrameScriptSlotSafety(t *testing.T) {
	// Deletion watches r.key(id). Pin the complete transaction body so adding
	// any command or operand requires a new slot review.
	const conditionalDelete = `func(pipe redis.Pipeliner) error {
	pipe.Del(ctx, key)
	return nil
}`
	redistestcluster.AuditScripts(t, "appendLua", "currentLua", "Watch:key", conditionalDelete)
	r := &Redis{prefix: "slot-test:"}
	for _, id := range []string{"call", "{untrusted}", "~encoded"} {
		for _, script := range []string{appendLua, currentLua} {
			redistestcluster.SameSlot(t, r.key(id))
			for _, ref := range regexp.MustCompile(`KEYS\[([^]]+)\]`).FindAllStringSubmatch(script, -1) {
				require.Equal(t, "1", ref[1], "frame operations must remain single-key")
			}
		}
	}
}
