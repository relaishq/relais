package privateapi

// ContractVersion identifies private worker, relay and control HTTP payloads.
// Change it when their versioned request/response fixtures change. This is a
// release contract, not runtime negotiation or authentication.
// Version 33 adds the model bridge block to worker agent status.
const ContractVersion = 33
