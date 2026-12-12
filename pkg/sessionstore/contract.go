package sessionstore

// ScriptContractVersion identifies the persisted tuples and lifecycle semantics
// shared by the session, component, route, index, control, relay-lease and frame-cache scripts.
// Bump it for an incompatible change. A script-only optimization may retain it
// only with a reviewed note that persisted state and wire behaviour are unchanged in testdata/script-contract.json.
// Contract 15 adds worker retirement receipts to contract 14's usage delivery acknowledgement.
const ScriptContractVersion = 15

// KeyContractVersion identifies Redis key names, escaping and Cluster hash tags.
// Change it when the versioned sessionstore/framecache key fixtures change.
// Layout 9 adds the worker idle record to layout 8's usage delivery receipt.
const KeyContractVersion = 9
