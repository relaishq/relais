package privateapi

// ContractVersion identifies private worker, relay and control HTTP payloads.
// Change it when their versioned request/response fixtures change. This is a
// release contract, not runtime negotiation or authentication.
// Version 37 adds the worker's carrier_unavailable refusal of a create.
// Version 38 adds the worker's agent identity to its status.
const ContractVersion = 38
