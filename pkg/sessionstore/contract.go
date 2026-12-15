package sessionstore

// ScriptContractVersion identifies the persisted tuples and lifecycle semantics
// shared by the session, component, route, index, control, relay-lease and frame-cache scripts.
// Bump it for an incompatible change. A script-only optimization may retain it
// only with a reviewed note that persisted state and wire behaviour are unchanged in testdata/script-contract.json.
// Contract 17 fences dispatch across participant retirement.
// Contract 18 stores the worker name and instance as the lease owner.
// Contract 19 adds a read-only control-epoch check for relay enrollment.
// Contract 20 atomically admits and fences per-call TURN carriers.
// Contract 21 records relay relaunch evidence and clears a relay retirement fence.
// Contract 22 records the proposing control epoch and commits idle, retiring the desired generation.
const ScriptContractVersion = 22

// KeyContractVersion identifies Redis key names, escaping and Cluster hash tags.
// Change it when the versioned sessionstore/framecache key fixtures change.
// Layout 11 adds the deployment-slot dispatch fence.
// Layout 12 keys each worker index by its owner ID.
// Layout 13 retains carrier identity in the session terminal receipt.
const KeyContractVersion = 13
