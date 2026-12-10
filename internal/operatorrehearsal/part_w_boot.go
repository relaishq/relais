package operatorrehearsal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	j "github.com/relaishq/relais/internal/operatorevidence/workerjudge"
)

const coldHostCheck = `set -eu
test ! -e /opt/relais/bin
test ! -e /etc/relais/node.json
test ! -e /run/relais
test ! -e /var/lib/rehearsal/boot-status
if command -v nft >/dev/null; then exit 1; fi
for tool in bash curl python3 sha256sum dnf timeout install sysctl systemctl useradd chronyc; do
  command -v "$tool" >/dev/null
done
`

// The group supplies a new primary interface. The production load script
// discovers its address and derives the worker registration name itself.
func (d *Deployment) newGroupHost(ctx context.Context, slot, address string) (*Topology, error) {
	topology := *d.Topology
	topology.Hosts = maps.Clone(topology.Hosts)
	host := topology.Hosts["w1"]
	if host.Resource != "WorkerPool" || !strings.Contains(host.Metadata.Files["/etc/relais/node.env"].Content, "NODE_PRIVATE=auto\n") {
		return nil, errors.New("worker-group-template-missing")
	}
	host.Slot, host.IP = slot, address
	topology.Hosts[slot] = host
	ca, err := os.ReadFile(filepath.Join(d.Work, "tls/store/ca.crt"))
	if err != nil {
		return nil, err
	}
	return &topology, d.createHost(ctx, &topology, slot, topology.Config.Name+"-host", ca, true)
}

// A nonzero caller origin requests an exit measurement for an abrupt fault.
func (d *Deployment) removeMember(ctx context.Context, slot string, orderly bool, origin time.Time) (*j.Bounds, error) {
	id := d.containerIDs[slot]
	if !dockerID.MatchString(id) {
		return nil, errors.New("worker-container-unconfirmed")
	}
	if d.trace != nil {
		if c := d.trace.collectors[slot]; c != nil {
			c.Retiring()
		}
	}
	var end *j.Bounds
	if orderly {
		// The image stop signal asks systemd to shut down the whole host.
		if _, err := d.command(ctx, "orderly-worker-shutdown", []string{"docker", "stop", "--time", "90", id}, nil); err != nil {
			return nil, err
		}
	} else if !origin.IsZero() {
		// Default SIGKILL waits for container exit. Exclude removal of the
		// writable layer and replacement boot from the process-end bracket.
		lower := time.Since(origin)
		if _, err := d.command(ctx, "kill-worker", []string{"docker", "kill", id}, nil); err != nil {
			return nil, err
		}
		end = &j.Bounds{Lower: lower, Upper: time.Since(origin)}
	}
	_, err := d.command(ctx, "remove-worker", []string{"docker", "rm", "-f", id}, nil)
	if err == nil {
		delete(d.containerIDs, slot)
	}
	return end, err
}

// Each negative starts with an unused address and an empty container root. It
// must fail at the expected production boot step and leave no running worker.
func (d *Deployment) workerBootControls(ctx context.Context) error {
	for i, control := range []struct{ name, withhold, cause string }{
		{"dependency", `mv "$(command -v curl)" /run/rehearsal-withheld-curl`, "curl: command not found"},
		{"credential", "", "secret preparation failed; start refused"},
	} {
		slot := "no-" + control.name
		_, err := d.newGroupHost(ctx, slot, fmt.Sprintf("10.42.10.%d", 220+i))
		if err != nil {
			return err
		}
		if control.withhold != "" {
			err = d.shell(ctx, slot, "withhold-"+control.name, control.withhold)
		} else {
			// Only this member's private, read-only-mounted delivery bundle is changed.
			err = os.Remove(filepath.Join(d.Work, "hosts", slot, "secrets", "WorkerCredential"))
		}
		if err != nil {
			return err
		}
		args, err := d.execArgs(slot, []string{"-e", "RELAIS_TEST_ARCHIVE_URL=file:///release.tar.gz"}, "bash", "/rehearsal/user-data.sh")
		if err != nil {
			return err
		}
		result := d.Runner.Run(ctx, Command{Label: "withheld-boot", Args: args})
		if result.Err != nil || result.Code == nil || *result.Code <= 0 || result.Truncated || !strings.Contains(string(result.Stderr), control.cause) {
			return errors.New("withheld-" + control.name + "-failure-unproven")
		}
		if err = d.shell(ctx, slot, "refused-"+control.name, `test -e /var/lib/rehearsal/group-state-read
if systemctl is-active --quiet relais-worker.service; then exit 1; fi
test ! -e /run/relais/worker.env
`); err != nil {
			return err
		}
		if _, err = d.removeMember(ctx, slot, false, time.Time{}); err != nil {
			return err
		}
	}
	return nil
}
