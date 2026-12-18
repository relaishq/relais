"""Offline R-only service restoration transcripts."""
from contextlib import contextmanager
from pathlib import Path
import unittest
from unittest.mock import patch
import preview_process as host
from preview_process_test import Transcript, P
exec(Path(__file__).with_name("relay_loss_process.py").read_text(),host.__dict__)
P2 = dict(P, slot="relay-two", relayTwo="http://10.0.0.5:24700")
PRIMARY, STANDBY = host.RELAY_UNITS


@contextmanager
def pidfd(t, unit=P["activeUnit"], exit_pid="0", missing=False, on_open=None, failure=None):
    """Route the exact-PID SIGTERM through the transcript; nothing is signalled."""
    def opened(pid):
        t.calls.append(["pidfd_open", pid])
        if on_open:
            on_open()
        if missing:
            raise ProcessLookupError()
        return pid
    def send(fd, sig):
        t.calls.append(["signal", fd, sig])
        if isinstance(failure, ProcessLookupError):
            # ESRCH: the process exited after the checks, e.g. fenced.
            t.pids[unit] = exit_pid
        if failure:
            raise failure
        t.pids[unit] = exit_pid
    with patch.object(host.os, "pidfd_open", opened, create=True), patch.object(host.signal, "pidfd_send_signal", send, create=True), patch.object(host.os, "close"):
        yield


@contextmanager
def clock(now=None):
    """A fake monotonic clock that sleep, and optionally a slow probe, advance."""
    now = now if now is not None else [0.0]
    def sleep(seconds):
        now[0] += seconds
    with patch.object(host.time, "monotonic", lambda: now[0]), patch.object(host.time, "sleep", sleep):
        yield now


class RelayTwo(Transcript):
    """relay-two after both units stopped: start forks, then the outcome varies."""
    def __init__(self, primary="444", standby="555", log=None, listener=None, epoch=7, late=None, exits_after_wait=False):
        super().__init__()
        self.started = {PRIMARY: primary, STANDBY: standby}
        self.log, self.listener, self.epoch = log, listener, epoch
        # late: seconds a probe ("http" or "journalctl") takes on the fake clock.
        self.late, self.now, self.exits_after_wait = late or {}, [0.0], exits_after_wait

    def command(self, args):
        if args[0] == "ss":
            self.calls.append(args)
            pid = self.listener(self) if self.listener else self.pids[PRIMARY]
            return "" if pid in (None, "0") else f'LISTEN 0 128 10.0.0.5:24700 0.0.0.0:* users:(("relay",pid={pid},fd=1))'
        if args[0] == "journalctl":
            self.calls.append(args)
            self.now[0] += self.late.get("journalctl", 0)
            log = self.log if self.log is not None else f"2026/12/18 09:00:00 STANDBY_WAIT pid={self.pids[STANDBY]} lease=preview-two"
            if self.exits_after_wait:
                self.pids[STANDBY] = "0"
            return log
        if args[1] == "start":
            self.calls.append(args)
            self.pids[args[-1]] = self.started[args[-1]]
            return ""
        return super().command(args)

    def http(self, url, method="GET"):
        self.calls.append(["http", url])
        self.now[0] += self.late.get("http", 0)
        return {} if self.epoch is None else {"continuity": {"epoch": self.epoch}}


class RelayLossRestorationTests(unittest.TestCase):
    def test_relay_loss_stop_confirms_normal_stop(self):
        t = Transcript()
        with patch.object(host, "command", t.command), patch.object(host, "http", t.http), patch.object(host.pathlib.Path, "exists", return_value=False), pidfd(t):
            self.assertEqual(host.relay_loss_execute("relay-loss-stop", P), {"completed": True})
        self.assertIn(["signal", 111, host.signal.SIGTERM], t.calls)
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls), "never stop by unit name")
        self.assertEqual(t.pids[P["activeUnit"]], "0")

    def test_relay_loss_stop_refuses_changed_active(self):
        t = Transcript()
        def changed(args):
            if args[0] == "ss":
                t.calls.append(args)
                return 'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid=222,fd=1))'
            return t.command(args)
        with patch.object(host, "command", changed), patch.object(host, "http", t.http), patch.object(host.time, "sleep") as sleep:
            with self.assertRaisesRegex(ValueError, "active relay changed"):
                host.relay_loss_execute("relay-loss-stop", P)
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))
        self.assertEqual(sleep.call_count, 50)

    def test_relay_loss_stop_waits_for_late_systemd_exit(self):
        # The listener closes before systemd reaps the fenced relay.
        for listener in ("222", None):
            with self.subTest(listener=listener):
                t = Transcript()
                polls = []
                def late(args):
                    if args[0] == "ss":
                        t.calls.append(args)
                        return "" if listener is None else f'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid={listener},fd=1))'
                    if args[:5] == ["systemctl", "show", "--value", "-p", "MainPID"] and len(polls) < 4:
                        polls.append(args)
                        return "111"
                    if args[:5] == ["systemctl", "show", "--value", "-p", "MainPID"]:
                        t.pids[P["activeUnit"]] = "0"
                    return t.command(args)
                with patch.object(host, "command", late), patch.object(host, "http", t.http), patch.object(host.time, "sleep") as sleep, patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists:
                    self.assertEqual(host.relay_loss_execute("relay-loss-stop", P), {"completed": True})
                exists.assert_called_once_with(Path("/proc/111"))
                self.assertEqual(sleep.call_count, 3)
                self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_refuses_unknown_unit(self):
        t = Transcript()
        with patch.object(host, "command", t.command), patch.object(host, "http", t.http):
            with self.assertRaisesRegex(ValueError, "active relay unit unknown"):
                host.relay_loss_execute("relay-loss-stop", dict(P, activeUnit="relais-control.service"))
        self.assertEqual(t.calls, [])

    def test_relay_loss_stop_accepts_already_exited_unit(self):
        for unit, old_pid, listener in (
            ("relais-relay.service", "111", "222"),
            ("relais-relay.service", "111", None),
            ("relais-relay-standby.service", "222", "111"),
            ("relais-relay-standby.service", "222", None),
        ):
            with self.subTest(unit=unit, listener=listener):
                p = dict(P, activeUnit=unit)
                t = Transcript()
                t.pids[unit] = "0"
                def exited(args):
                    if args[0] == "ss":
                        t.calls.append(args)
                        return "" if listener is None else f'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid={listener},fd=1))'
                    if args[:5] == ["systemctl", "show", "--value", "-p", "ExecMainPID"]:
                        t.calls.append(args)
                        return old_pid
                    return t.command(args)
                with patch.object(host, "command", exited), patch.object(host, "http", t.http), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists:
                    self.assertEqual(host.relay_loss_execute("relay-loss-stop", p), {"completed": True})
                exists.assert_called_once_with(Path(f"/proc/{old_pid}"))
                self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_accepts_exit_during_inspection(self):
        for listener in ("222", None):
            with self.subTest(listener=listener):
                t = Transcript()
                def exits(args):
                    if args[0] == "ss":
                        t.calls.append(args)
                        t.pids[P["activeUnit"]] = "0"
                        return "" if listener is None else f'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid={listener},fd=1))'
                    return t.command(args)
                with patch.object(host, "command", exits), patch.object(host, "http", t.http), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists:
                    self.assertEqual(host.relay_loss_execute("relay-loss-stop", P), {"completed": True})
                exists.assert_called_once_with(Path("/proc/111"))
                self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_accepts_exit_just_before_signal(self):
        t = Transcript()
        def exits():
            t.pids[P["activeUnit"]] = "0"
        with patch.object(host, "command", t.command), patch.object(host.pathlib.Path, "exists", return_value=False), pidfd(t, missing=True, on_open=exits):
            self.assertEqual(host.relay_loss_execute("relay-loss-stop", P), {"completed": True})
        self.assertIn(["pidfd_open", 111], t.calls)
        self.assertFalse(any(c[0] == "signal" or c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_refuses_unconfirmed_exit(self):
        for main_pid, old_exists in (("111", False), ("0", True)):
            with self.subTest(main_pid=main_pid, old_exists=old_exists):
                t = Transcript()
                with patch.object(host, "command", t.command), patch.object(host, "http", t.http), patch.object(host.pathlib.Path, "exists", return_value=old_exists), patch.object(host.time, "sleep") as sleep, pidfd(t, exit_pid=main_pid):
                    with self.assertRaisesRegex(ValueError, "relay predecessor exit unconfirmed"):
                        host.relay_loss_execute("relay-loss-stop", P)
                self.assertEqual(sum(c[0] == "signal" for c in t.calls), 1)
                self.assertEqual(sleep.call_count, 100 if main_pid == "111" else 0)

    def test_relay_loss_stop_refuses_unconfirmed_already_exited_pid(self):
        for old_pid, old_exists in (("111", True), ("0", False)):
            with self.subTest(old_pid=old_pid, old_exists=old_exists):
                t = Transcript()
                t.pids[P["activeUnit"]] = "0"
                def unconfirmed(args):
                    if args[:5] == ["systemctl", "show", "--value", "-p", "ExecMainPID"]:
                        t.calls.append(args)
                        return old_pid
                    return t.command(args)
                with patch.object(host, "command", unconfirmed), patch.object(host.pathlib.Path, "exists", return_value=old_exists):
                    with self.assertRaisesRegex(ValueError, "relay predecessor exit unconfirmed"):
                        host.relay_loss_execute("relay-loss-stop", P)
                self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_refuses_running_unit_without_listener(self):
        t = Transcript()
        def no_listener(args):
            if args[0] == "ss":
                t.calls.append(args)
                return ""
            return t.command(args)
        with patch.object(host, "command", no_listener), patch.object(host.pathlib.Path, "exists", return_value=False), patch.object(host.time, "sleep") as sleep:
            with self.assertRaisesRegex(ValueError, "active relay unit unknown"):
                host.relay_loss_execute("relay-loss-stop", P)
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))
        self.assertEqual(sleep.call_count, 50)

    def test_relay_loss_stop_accepts_takeover_after_on_failure_restart(self):
        # The successor fenced the inspected relay (111); Restart=on-failure
        # already relaunched this unit as a waiting relay (333).
        t = Transcript()
        t.pids[P["activeUnit"]] = "333"
        def moved(args):
            if args[0] == "ss":
                t.calls.append(args)
                return 'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid=222,fd=1))'
            return t.command(args)
        with patch.object(host, "command", moved), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists:
            self.assertEqual(host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111)), {"completed": True})
        exists.assert_called_once_with(Path("/proc/111"))
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))
        self.assertEqual(t.pids[P["activeUnit"]], "333", "the waiting relay keeps running")

    def test_relay_loss_stop_accepts_restart_during_wait(self):
        # The inspected relay self-exits after inspection and its unit
        # relaunches a waiting relay while this step waits.
        t = Transcript()
        polls = []
        def relaunched(args):
            if args[0] == "ss":
                t.calls.append(args)
                return 'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid=222,fd=1))'
            if args[:5] == ["systemctl", "show", "--value", "-p", "MainPID"]:
                polls.append(args)
                return "111" if len(polls) < 3 else "333"
            return t.command(args)
        with patch.object(host, "command", relaunched), patch.object(host.time, "sleep"), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists:
            self.assertEqual(host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111)), {"completed": True})
        exists.assert_called_once_with(Path("/proc/111"))
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_with_inspected_pid_stops_live_active(self):
        t = Transcript()
        with patch.object(host, "command", t.command), patch.object(host.pathlib.Path, "exists", return_value=False), pidfd(t):
            self.assertEqual(host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111)), {"completed": True})
        self.assertIn(["signal", 111, host.signal.SIGTERM], t.calls)

    def test_relay_loss_stop_never_signals_a_replacement(self):
        # The step samples PID 111 as the listener, then stalls. Meanwhile 111
        # exits and Restart=on-failure relaunches the unit as 333. A stop by
        # unit name would end 333; the pinned exact-PID signal cannot.
        for gone in (True, False):
            with self.subTest(pidfd_refused=gone):
                t = Transcript()
                def relaunch():
                    t.pids[P["activeUnit"]] = "333"
                with patch.object(host, "command", t.command), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists, pidfd(t, missing=gone, on_open=relaunch):
                    self.assertEqual(host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111)), {"completed": True})
                exists.assert_called_once_with(Path("/proc/111"))
                self.assertFalse(any(c[0] == "signal" or c[:2] == ["systemctl", "stop"] for c in t.calls))
                self.assertEqual(t.pids[P["activeUnit"]], "333", "the replacement keeps running")

    def test_relay_loss_stop_pinned_pid_reuse_never_signals(self):
        # PID 111 now names a waiting relay without the listener: fail closed.
        t = Transcript()
        listeners = iter(["111", "222"])
        def reused(args):
            if args[0] == "ss":
                t.calls.append(args)
                return f'LISTEN 0 128 10.0.0.2:24700 0.0.0.0:* users:(("relay",pid={next(listeners)},fd=1))'
            return t.command(args)
        with patch.object(host, "command", reused), patch.object(host.pathlib.Path, "exists", return_value=True), patch.object(host.time, "sleep"), pidfd(t):
            with self.assertRaisesRegex(ValueError, "active relay changed"):
                host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111))
        self.assertFalse(any(c[0] == "signal" or c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_refuses_live_inspected_pid(self):
        # The unit relaunched, but the inspected process still exists.
        t = Transcript()
        t.pids[P["activeUnit"]] = "333"
        with patch.object(host, "command", t.command), patch.object(host.pathlib.Path, "exists", return_value=True):
            with self.assertRaisesRegex(ValueError, "relay predecessor exit unconfirmed"):
                host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111))
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def test_relay_loss_stop_confirms_exit_when_signal_finds_no_process(self):
        # A successor fenced the inspected relay between the checks and the
        # signal; the existing exit confirmation decides, not an unknown result.
        for exit_pid in ("0", "333"):
            with self.subTest(exit_pid=exit_pid):
                t = Transcript()
                with patch.object(host, "command", t.command), patch.object(host.pathlib.Path, "exists", autospec=True, return_value=False) as exists, patch.object(host.time, "sleep"), pidfd(t, exit_pid=exit_pid, failure=ProcessLookupError()):
                    self.assertEqual(host.relay_loss_execute("relay-loss-stop", dict(P, activePid=111)), {"completed": True})
                exists.assert_called_once_with(Path("/proc/111"))
                self.assertEqual(sum(c[0] == "signal" for c in t.calls), 1)

    def test_relay_loss_stop_failed_signal_is_not_replayed(self):
        t = Transcript()
        with patch.object(host, "command", t.command), patch.object(host, "http", t.http), pidfd(t, failure=PermissionError("refused")):
            with self.assertRaises(PermissionError):
                host.relay_loss_execute("relay-loss-stop", P)
        self.assertEqual(sum(c[0] == "signal" for c in t.calls), 1)
        self.assertFalse(any(c[:2] == ["systemctl", "stop"] for c in t.calls))

    def start_pair(self, t):
        with patch.object(host, "command", t.command), patch.object(host, "http", t.http), patch.object(host, "configure") as configure, patch.object(host.pathlib.Path, "exists", return_value=False), clock(t.now):
            return host.relay_loss_execute("relay-start", P2), configure

    def test_relay_two_restarts_both_units_after_confirmed_exit(self):
        # relay-two installs a primary and a standby; either may hold the cut-off epoch.
        for exited in (None, PRIMARY, STANDBY):
            with self.subTest(exited=exited):
                t = RelayTwo()
                if exited:
                    t.pids[exited] = "0"
                result, configure = self.start_pair(t)
                self.assertEqual(result, {"completed": True, "restored": True})
                starts = [t.calls.index(["systemctl", "start", u]) for u in host.RELAY_UNITS]
                for unit in host.RELAY_UNITS:
                    stop = t.calls.index(["systemctl", "stop", unit])
                    self.assertLess(stop, min(starts))
                    self.assertIn(["systemctl", "show", "--value", "-p", "MainPID", unit], t.calls[stop+1:min(starts)])
                self.assertIn(["http", P2["relayTwo"] + "/status"], t.calls[starts[0]:starts[1]], "the primary claims before the standby starts")
                self.assertEqual(configure.call_args_list, [unittest.mock.call(PRIMARY, "relay", P["targetDir"]), unittest.mock.call(STANDBY, "relay-standby", P["targetDir"])])

    def test_relay_two_accepts_either_waiting_line(self):
        # The pinned Part R release logs STANDBY_WAIT only; #669 adds RELAY_LEASE_WAIT.
        for log in ("2026/12/18 09:00:00 STANDBY_WAIT pid=555 lease=preview-two",
                    "2026/12/18 09:00:00 RELAY_LEASE_WAIT pid=555 lease=preview-two holder_pid=444 epoch=7",
                    "2026/12/18 09:00:00 STANDBY_WAIT pid=555 lease=preview-two\n2026/12/18 09:00:00 RELAY_LEASE_WAIT pid=555 lease=preview-two holder_pid=444 epoch=7"):
            with self.subTest(log=log):
                self.assertEqual(self.start_pair(RelayTwo(log=log))[0], {"completed": True, "restored": True})

    def test_relay_two_definite_failures_are_unrestored(self):
        # A definite failure completes the step with restored=false; the gate
        # records relay-loss-restore-failed instead of an unknown result.
        # After the standby logs its wait, it holds the listener instead of waiting.
        standby_listens = lambda t: t.pids[STANDBY] if any(c[0] == "journalctl" for c in t.calls) else t.pids[PRIMARY]
        for name, t, standby_started in (
            ("primary never listens", RelayTwo(listener=lambda t: None), False),
            ("primary serves no epoch", RelayTwo(epoch=None), False),
            ("primary claim after its deadline", RelayTwo(late={"http": 33}), False),
            ("standby exits", RelayTwo(standby="0"), True),
            ("standby exits after its wait", RelayTwo(exits_after_wait=True), True),
            ("standby never waits", RelayTwo(log="relay started"), True),
            ("another pid waited", RelayTwo(log="STANDBY_WAIT pid=999 lease=preview-two"), True),
            ("wrong lease", RelayTwo(log="STANDBY_WAIT pid=555 lease=preview"), True),
            ("wrong holder", RelayTwo(log="RELAY_LEASE_WAIT pid=555 lease=preview-two holder_pid=999 epoch=7"), True),
            ("right line beside a wrong holder", RelayTwo(log="STANDBY_WAIT pid=555 lease=preview-two\nRELAY_LEASE_WAIT pid=555 lease=preview-two holder_pid=999 epoch=7"), True),
            ("standby wait after its deadline", RelayTwo(late={"journalctl": 20}), True),
            ("standby took the slot", RelayTwo(listener=standby_listens), True),
        ):
            with self.subTest(name):
                self.assertEqual(self.start_pair(t)[0], {"completed": True, "restored": False})
                self.assertEqual(["systemctl", "start", STANDBY] in t.calls, standby_started)

    def test_unconfirmed_predecessor_never_starts(self):
        t = Transcript()
        with patch.object(host, "command", t.command), patch.object(host, "configure") as configure, patch.object(host.pathlib.Path, "exists", return_value=True):
            with self.assertRaisesRegex(ValueError, "predecessor exit unconfirmed"):
                host.relay_loss_execute("relay-start", dict(P, slot="relay-two"))
        configure.assert_not_called()
        self.assertFalse(any(c[:2] == ["systemctl", "start"] for c in t.calls))

    def test_lost_stop_is_not_replayed(self):
        t = Transcript()
        def lost(args):
            if args[:2] == ["systemctl", "stop"]:
                t.calls.append(args)
                raise TimeoutError("unknown stop")
            return t.command(args)
        with patch.object(host, "command", lost), patch.object(host, "configure") as configure:
            with self.assertRaises(TimeoutError):
                host.relay_loss_execute("relay-start", dict(P, slot="relay-two"))
        self.assertEqual(sum(c[:2] == ["systemctl", "stop"] for c in t.calls), 1)
        configure.assert_not_called()

    def test_primary_cannot_start_second_nonstandby(self):
        with patch.object(host, "command") as command:
            with self.assertRaisesRegex(ValueError, "requires relay-two"):
                host.relay_loss_execute("relay-start", dict(P, slot="relay"))
        command.assert_not_called()
