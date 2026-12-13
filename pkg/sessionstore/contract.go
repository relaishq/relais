package sessionstore

// ScriptContractVersion identifies the persisted tuples and lifecycle semantics
// shared by the session, component, route, index, control, relay-lease and frame-cache scripts.
// Bump it for an incompatible change. A script-only optimization may retain it
// only with a reviewed note that persisted state and wire behaviour are unchanged in testdata/script-contract.json.
// Contract 17 stores the worker name and instance as the lease owner.
const ScriptContractVersion = 17

// KeyContractVersion identifies Redis key names, escaping and Cluster hash tags.
// Change it when the versioned sessionstore/framecache key fixtures change.
// Layout 11 keys each worker index by its owner ID.
const KeyContractVersion = 11
