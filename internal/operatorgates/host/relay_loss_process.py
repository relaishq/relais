"""R-only restoration. Appended only to the two R service step scripts."""
RELAY_UNITS = ("relais-relay.service", "relais-relay-standby.service")


def relay_main_pid(unit):
    return int(command(["systemctl", "show", "--value", "-p", "MainPID", unit]))


def relay_listeners(url):
    # Listener ownership needs no HTTP read that could race a self-exit.
    address = urlparse(url).netloc
    return re.findall(re.escape(address) + r"\s+.*?pid=(\d+)", command(["ss", "-H", "-lntp"]))


def relay_terminate(unit, pid, url):
    """SIGTERM exactly the inspected relay; never a successor in its unit.

    Restart=on-failure can relaunch the unit between inspection and this step,
    so a stop by unit name could end the replacement. The pidfd pins the
    process before its identity is checked again.
    """
    try:
        fd = os.pidfd_open(pid)
    except ProcessLookupError:
        return False
    try:
        if relay_main_pid(unit) != pid or relay_listeners(url) != [str(pid)]:
            return False
        signal.pidfd_send_signal(fd, signal.SIGTERM)
        return True
    finally:
        os.close(fd)


def relay_loss_execute(op, p, evidence=None):
    if op == "relay-loss-stop":
        unit = p["activeUnit"]
        if unit not in RELAY_UNITS:
            raise ValueError("active relay unit unknown")
        current = relay_main_pid(unit)
        # The inspected PID names the process to stop. Restart=on-failure units
        # can already run a new waiting relay under the same unit name; older
        # callers without it use the unit's current or last main PID.
        old = int(p.get("activePid") or 0)
        if old <= 0:
            # systemd retains the last main PID after a failed relay exits.
            old = current or int(command(["systemctl", "show", "--value", "-p", "ExecMainPID", unit]))
        if current > 0 and current == old:
            matches = relay_listeners(p["relay"])
            signalled = matches == [str(old)] and relay_terminate(unit, old, p["relay"])
            # A SIGTERM exit releases the lease within a few seconds. Otherwise
            # a self-exiting relay closes its listener before systemd records
            # the exit, and an on-failure unit may then relaunch a waiting
            # relay. Wait briefly; never signal another process.
            for _ in range(100 if signalled else 50):
                if relay_main_pid(unit) != old:
                    break
                time.sleep(0.1)
            else:
                if signalled:
                    raise ValueError("relay predecessor exit unconfirmed")
                raise ValueError("active relay changed" if matches else "active relay unit unknown")
        # Only the inspected predecessor must be gone. A relaunched waiting
        # relay in this unit stays: it cannot claim while a healthy relay holds
        # the lease. Never infer recovery here: R's rejoin loop checks epoch,
        # workers and health.
        if relay_main_pid(unit) == old or old <= 0 or pathlib.Path(f"/proc/{old}").exists():
            raise ValueError("relay predecessor exit unconfirmed")
        return {"completed": True}
    if op != "relay-start" or p.get("slot") != "relay-two":
        raise ValueError("relay-start requires relay-two")
    # relay-two runs a primary and a standby unit, like the first relay host.
    # Either may hold the cut-off epoch, so stop both and confirm each exit
    # before restarting the pair: the primary claims a new epoch and the
    # standby waits behind it.
    # Stop even an exited unit: it cancels a pending on-failure restart.
    olds = {}
    for unit in RELAY_UNITS:
        olds[unit] = relay_main_pid(unit)
        command(["systemctl", "stop", unit])
    for unit, old in olds.items():
        if relay_main_pid(unit) != 0 or old > 0 and pathlib.Path(f"/proc/{old}").exists():
            raise ValueError("relay predecessor exit unconfirmed")
    primary, standby = RELAY_UNITS
    url = p["relayTwo"]
    # Both units are Type=simple: a successful start proves only a fork.
    # Confirm the outcome: the primary claimed and serves the slot, then the
    # standby runs and waits behind it.
    configure(primary, "relay", p["targetDir"])
    command(["systemctl", "start", primary])
    until = time.monotonic() + 30
    while True:
        pid = relay_main_pid(primary)
        if pid > 0 and relay_listeners(url) == [str(pid)]:
            try:
                status = http(url + "/status")
            except (OSError, ValueError):
                status = {}
            if (status.get("continuity") or {}).get("epoch", 0) > 0:
                break
        if time.monotonic() >= until:
            raise ValueError("relay claim evidence missing")
        time.sleep(0.1)
    configure(standby, "relay-standby", p["targetDir"])
    started = int(time.time())
    command(["systemctl", "start", standby])
    until = time.monotonic() + 15
    while True:
        waiting = relay_main_pid(standby)
        log = command(["journalctl", "-u", standby, "--since", "@" + str(started), "--no-pager", "-o", "cat"])
        # The pinned Part R release logs only STANDBY_WAIT; later releases
        # also log RELAY_LEASE_WAIT once they observe the holder.
        if waiting > 0 and (f"STANDBY_WAIT pid={waiting} lease=" in log or f"RELAY_LEASE_WAIT pid={waiting} lease=" in log):
            break
        if time.monotonic() >= until:
            raise ValueError("standby waiting evidence missing")
        time.sleep(0.1)
    # The standby waits only while the same primary still holds the slot.
    if relay_main_pid(primary) != pid or relay_main_pid(standby) != waiting or relay_listeners(url) != [str(pid)]:
        raise ValueError("relay pair changed during start")
    return {"completed": True}
