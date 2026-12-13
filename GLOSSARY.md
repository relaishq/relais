# Relais glossary

## Checkpoint module

**Checkpoint module**:
The per-call authority for admitting resumable state, preserving its write reservations, and recognizing the exact state acknowledged by the session store. A checkpoint is a successful fenced store write; accepting local state or beginning a write is not a durable acknowledgement.
_Avoid_: Snapshot writer (covers only part of the concept)

## Worker observation

**Worker observation**: The control plane's knowledge of one registered worker's liveness, rejoin progress, drain state and placement eligibility. A failed status read leaves liveness unproven; heartbeat expiry establishes death.
_Avoid_: Worker health check, ownership authority

## Planned-move recovery

**Planned-move recovery**: The control plane's continuation of one call's transfer through rollback, confirmation or interruption, keeping ownership, media state and the relay hold together until the recipient runs or a terminal outcome is known. A confirmed live export remains distinct from checkpoint-based takeover.
_Avoid_: Move retry helper, crash-only recovery

## Accepted-event module

**Accepted-event module**:
The per-call authority for accepting one agent event with its application state, consumed input position and host effects as one complete local change. Local acceptance is distinct from a successful checkpoint.
_Avoid_: Effect publisher (covers only part of the concept)

## Target wait

**Target wait**: The bounded period in which an unrequested takeover observes worker liveness and destination eligibility before declaring that no destination can recover the call. A live source keeps all its calls when every remaining ownership is confirmed and no transfer has been issued for that worker in its death cycle.
_Avoid_: Target retry count, worker-death grace period

## Carrier

**Carrier** (proposed, ADR 0018): A temporary TURN allocation through which a function worker
serves one cold call while the deployment's media host starts. The worker
keeps the allocation available for rollback until the call confirms on the
deployment relay and the release grace elapses.
_Avoid_: Deployment relay, TURN server (one server can host many allocations)

## Carrier slot

**Carrier slot** (proposed, ADR 0018): The slot ID `turn:<call>` that a
call's relay assignment can name for its carrier. It never joins the relay
set and is never a placement target.
_Avoid_: Relay assignment, placement target

## Owner ID

**Owner ID** (proposed, ADR 0018): The worker name and instance ID used in
session leases and the per-worker index. An inbound worker uses its configured
name. Control's private-network registration binds its private address to
that owner ID. A dial-out worker authenticates its name and instance ID with
a signed hello and needs a leg token for each relay route. The owner ID
survives control reconnect for the same worker process. See [ADR 0018](docs/adr/0018-turn-cold-carrier.md).
_Avoid_: Worker address, session incarnation
