"""R-only restoration. Appended only to the two R service step scripts."""
RELAY_UNITS = ("relais-relay.service", "relais-relay-standby.service")


def relay_loss_execute(op, p, evidence=None):
    if op == "relay-loss-stop":
        unit = p["activeUnit"]
        if unit not in RELAY_UNITS:
            raise ValueError("active relay unit unknown")
        current = int(command(["systemctl", "show", "--value", "-p", "MainPID", unit]))
        # The inspected PID names the process to stop. Restart=on-failure units
        # can already run a new waiting relay under the same unit name; older
        # callers without it use the unit's current or last main PID.
        old = int(p.get("activePid") or 0)
        if old <= 0:
            # systemd retains the last main PID after a failed relay exits.
            old = current or int(command(["systemctl", "show", "--value", "-p", "ExecMainPID", unit]))
        if current > 0 and current == old:
            # Check listener ownership without an HTTP read that could race
            # self-exit. Only the requested unit's PID may be stopped.
            address = urlparse(p["relay"]).netloc
            matches = re.findall(re.escape(address) + r"\s+.*?pid=(\d+)", command(["ss", "-H", "-lntp"]))
            if matches == [str(old)]:
                command(["systemctl", "stop", unit])
            else:
                # A self-exiting relay closes its listener before systemd
                # records the exit, and an on-failure unit may then relaunch a
                # waiting relay. Wait briefly; never stop another unit.
                for _ in range(50):
                    if command(["systemctl", "show", "--value", "-p", "MainPID", unit]) != str(old):
                        break
                    time.sleep(0.1)
                else:
                    raise ValueError("active relay changed" if matches else "active relay unit unknown")
        # Only the inspected predecessor must be gone. A relaunched waiting
        # relay in this unit stays: it cannot claim while a healthy relay holds
        # the lease. Never infer recovery here: R's rejoin loop checks epoch,
        # workers and health.
        if command(["systemctl", "show", "--value", "-p", "MainPID", unit]) == str(old) or old <= 0 or pathlib.Path(f"/proc/{old}").exists():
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
        olds[unit] = int(command(["systemctl", "show", "--value", "-p", "MainPID", unit]))
        command(["systemctl", "stop", unit])
    for unit, old in olds.items():
        if command(["systemctl", "show", "--value", "-p", "MainPID", unit]) != "0" or old > 0 and pathlib.Path(f"/proc/{old}").exists():
            raise ValueError("relay predecessor exit unconfirmed")
    for unit, role in zip(RELAY_UNITS, ("relay", "relay-standby")):
        configure(unit, role, p["targetDir"])
        command(["systemctl", "start", unit])
    return {"completed": True}
