"""Characterize the default host inventory before optional host admission."""
import hashlib
import json
import tempfile
import unittest
from pathlib import Path
import preview_inventory as inventory

class FourHostTests(unittest.TestCase):
    def test_four_host_inventory_contract(self):
        self.assertEqual({slot: rows for slot, rows in inventory.UNITS.items() if slot in ("relay", "w1", "w2", "shared")}, {
            "relay": [("relay-primary", "relay"), ("relay-standby", "relay")],
            "w1": [("w1", "worker")], "w2": [("w2", "worker")],
            "shared": [("control", "control"), ("signal", "signal")]})
        for message, code in (("node topology differs", "topology"), ("stable target process not running", "not-running"), ("unreviewed unit start", "unit-start")):
            self.assertEqual(inventory.failure_category(ValueError(message)), code)

    def test_relay_two_inventories_its_standby_unit(self):
        # #669: R restoration stops and restarts both relay-two units, so the
        # preflight must review the standby's executable and overrides too.
        with tempfile.TemporaryDirectory(prefix="relay-two-") as folder:
            root = Path(folder)
            installed = root / "opt/relais/bin"
            installed.mkdir(parents=True)
            (root / "etc/relais").mkdir(parents=True)
            (root / "opt/relais/boot").mkdir()
            manifest = json.dumps(dict(version="0.4.1", commit="a" * 40)).encode()
            (installed / "compatibility.json").write_bytes(manifest)
            (installed / "relais-relay").write_text("fixture")
            (root / "opt/relais/boot/run.sh").write_bytes(b"reviewed")
            (root / "etc/relais/node.json").write_text(json.dumps(dict(architecture="arm64", components=["relay"], sha256="b" * 64)))
            other = root / "tmp/unreviewed-relay"
            other.parent.mkdir()
            other.write_text("other")
            pids = {"relais-relay.service": 41, "relais-relay-standby.service": 42}
            for pid in pids.values():
                (root / f"proc/{pid}").mkdir(parents=True)
                (root / f"proc/{pid}/exe").symlink_to(installed / "relais-relay")
                (root / f"proc/{pid}/cmdline").write_bytes(b"relais-relay\x00-standby\x00")
            pin = dict(version="0.4.1", commit="a" * 40, archiveSha256="b" * 64, manifestSha256=hashlib.sha256(manifest).hexdigest(), bootSha256=hashlib.sha256(b"reviewed").hexdigest())
            starts = {"relais-relay.service": "relay", "relais-relay-standby.service": "relay-standby"}
            environments, extra = {}, {}
            seen = []
            def run(args):
                if args[0] != "systemctl":
                    return "relais-relay version=0.4.1 commit=" + "a" * 40 + " date=fixture"
                seen.append(args[-1])
                if args[1] == "cat":
                    return "[Service]\nEnvironmentFile=/etc/relais/node.env\nEnvironmentFile=/run/relais/relay.env\nExecStart=/opt/relais/boot/run.sh " + starts[args[-1]] + extra.get(args[-1], "")
                if args[-2] == "Environment":
                    return environments.get(args[-1], "")
                return str(pids[args[-1]])
            result = inventory.collect("relay-two", [pin], root, run)
            self.assertEqual([r["name"] for r in result["participants"]], ["relay-two", "relay-two-standby"])
            self.assertIn("relais-relay-standby.service", seen)
            # The reviewed drop-in that configure() writes stays accepted.
            extra["relais-relay-standby.service"] = "\n# preview.conf\n[Service]\nEnvironment=RELAIS_BIN_DIR=/opt/relais/preview/0.4.1\nExecStart=\nExecStart=/opt/relais/boot/run.sh relay-standby"
            self.assertEqual(len(inventory.collect("relay-two", [pin], root, run)["participants"]), 2)
            # The same reviewed start with blanks around '=' is the same start.
            for unit, role in starts.items():
                extra[unit] = "\n[Service]\nExecStart =\nExecStart = /opt/relais/boot/run.sh " + role + " \t"
            self.assertEqual(len(inventory.collect("relay-two", [pin], root, run)["participants"]), 2)
            extra.clear()
            drop_in = "\n# /etc/systemd/system/{}.d/zz.conf\n[Service]\n"
            cases = []
            for unit in ("relais-relay.service", "relais-relay-standby.service"):
                # systemd also accepts blanks around '='.
                for directive in ("EnvironmentFile=/tmp/override.env", "EnvironmentFile=\nEnvironmentFile=/tmp/override.env", "ExecStartPre=/tmp/hook", "ExecStopPost=/tmp/hook",
                                  "EnvironmentFile = /etc/other.env", "ExecStartPre = /usr/bin/false", "  ExecStop\t=/tmp/hook", "EnvironmentFile =\nEnvironmentFile = /etc/other.env",
                                  "ExecStart =\nExecStart = /tmp/other-relay", "ExecStart = /tmp/second-start"):
                    error = "unreviewed unit start" if directive.startswith("ExecStart ") else "unknown service configuration"
                    cases.append((f"{unit} {directive}", lambda unit=unit, directive=directive: extra.update({unit: drop_in.format(unit) + directive}), error))
            for name, edit, error in cases + [
                ("standby override", lambda: environments.update({"relais-relay-standby.service": "RELAIS_BIN_DIR=/tmp/other"}), "unknown service configuration"),
                ("standby start", lambda: starts.update({"relais-relay-standby.service": "worker"}), "unreviewed unit start"),
                ("standby executable", lambda: ((root / "proc/42/exe").unlink(), (root / "proc/42/exe").symlink_to(other)), "running inode differs from installed binary"),
            ]:
                with self.subTest(name):
                    saved = (dict(environments), dict(starts))
                    extra.clear()
                    edit()
                    with self.assertRaisesRegex(ValueError, error):
                        inventory.collect("relay-two", [pin], root, run)
                    environments.clear(); environments.update(saved[0])
                    starts.clear(); starts.update(saved[1])
