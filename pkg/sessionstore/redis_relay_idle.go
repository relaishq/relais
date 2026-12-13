package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// A single bounded hash holds the proposal header and two fields per slot.
// Roster bytes are canonical, with decimal epochs to preserve uint64 in Lua.
const relayIdleLua = `
local op,holder,controlEpoch,generation,seq,slot,argument,epoch=unpack(ARGV)
if op=='prepare' or op=='freeze' or op=='complete' or op=='joined' then
 local lease=redis.call('HMGET',KEYS[3],'holder','epoch','expires')
 local clock=redis.call('TIME')
 local now=tonumber(clock[1])*1000+math.floor(tonumber(clock[2])/1000)
 if holder=='' or lease[1]~=holder or lease[2]~=controlEpoch or tonumber(lease[3])<=now then return 'lease_lost' end
end
local gate=redis.call('HMGET',KEYS[1],'generation','sequence','proposed')
if gate[1]~=generation or gate[2]~=seq or gate[3]~='1' then return 'conflict' end
local header=redis.call('HMGET',KEYS[2],'generation','sequence')
if header[1]~=generation or header[2]~=seq then
 if op~='freeze' then return 'conflict' end
 redis.call('DEL',KEYS[2])
 redis.call('HSET',KEYS[2],'generation',generation,'sequence',seq)
end
local rosterField,stateField='roster:'..slot,'state:'..slot
local raw=redis.call('HGET',KEYS[2],rosterField)
if op=='freeze' then
 if raw then return raw==argument and 'ok' or 'conflict' end
 if redis.call('HLEN',KEYS[2])>=2+2*tonumber(ARGV[9]) then return 'limit' end
 redis.call('HSET',KEYS[2],rosterField,argument,stateField,'{"joined":{},"released":false}')
 return 'ok'
end
if not raw then return 'conflict' end
local roster=cjson.decode(raw)
local state=cjson.decode(redis.call('HGET',KEYS[2],stateField))
if op=='complete' or op=='joined' then
 if raw~=argument then return 'conflict' end
 for id in pairs(roster) do
  if not state.joined[id] then return 'conflict' end
 end
 if op=='joined' or state.released then return 'ok' end
 state.released=true
elseif op=='prepare' or op=='check' or op=='record' then
 if roster[argument]~=epoch then return 'conflict' end
 if op~='record' then
  local key=KEYS[#KEYS]
  local field='relay:'..slot
  local sent=cjson.decode(redis.call('HGET',key,field) or '{}')
  if sent[argument]~=epoch then
   sent[argument]=epoch
   redis.call('HSET',key,field,cjson.encode(sent))
  end
  return 'ok'
 end
 if state.joined[argument] then return 'ok' end
 state.joined[argument]=true
else return 'conflict' end
redis.call('HSET',KEYS[2],stateField,cjson.encode(state))
return 'ok'
`

var relayIdleScript = redis.NewScript(relayIdleLua)

func (r *Redis) relayIdleKeys(op string) []string {
	key := r.controlKey()
	keys := []string{key + ":wake", key + ":idle-relays"}
	if op != "record" && op != "check" {
		keys = append(keys, key)
	}
	if op == "prepare" || op == "check" {
		keys = append(keys, r.retirementKey())
	}
	return keys
}

func (r *Redis) relayIdleOperation(ctx context.Context, op string, guard ControlLease, p RelayIdleProposal, arg string, epoch uint64) error {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	args := []any{op, guard.Holder, strconv.FormatUint(guard.Epoch, 10), p.Generation,
		strconv.FormatUint(p.Sequence, 10), p.Slot, arg, strconv.FormatUint(epoch, 10), maxIdleRelaySlots}
	result, err := relayIdleScript.Run(ctx, r.client, r.relayIdleKeys(op), args...).Text()
	if err != nil {
		return classify("relay_idle_"+op, err)
	}
	switch result {
	case "ok":
		return nil
	case "conflict":
		return ErrWakeConflict
	case "lease_lost":
		return ErrLeaseLost
	case "limit":
		return ErrControlLimit
	default:
		return errors.New("sessionstore: invalid relay idle reply")
	}
}

func (r *Redis) relayIdleRoster(ctx context.Context, op string, guard ControlLease, roster RelayIdleRoster) error {
	expected, err := roster.expected()
	if err != nil {
		return err
	}
	epochs := make(map[string]string, len(expected))
	for id, epoch := range expected {
		epochs[id] = strconv.FormatUint(epoch, 10)
	}
	raw, err := json.Marshal(epochs)
	if err != nil {
		return err
	}
	return r.relayIdleOperation(ctx, op, guard, roster.RelayIdleProposal, string(raw), 0)
}

func (r *Redis) FreezeRelayIdle(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.relayIdleRoster(ctx, "freeze", guard, roster)
}

func (r *Redis) CheckRelayIdleReceipts(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.relayIdleRoster(ctx, "joined", guard, roster)
}

func (r *Redis) CompleteRelayIdle(ctx context.Context, guard ControlLease, roster RelayIdleRoster) error {
	return r.relayIdleRoster(ctx, "complete", guard, roster)
}

func (r *Redis) relayIdleMember(ctx context.Context, op string, receipt RelayIdleReceipt) error {
	if !receipt.valid() || !validRelayIdleID(receipt.Instance) {
		return ErrWakeConflict
	}
	return r.relayIdleOperation(ctx, op, ControlLease{}, receipt.RelayIdleProposal, receipt.Instance, receipt.Epoch)
}

func (r *Redis) PrepareRelayIdleStop(ctx context.Context, guard ControlLease, receipt RelayIdleReceipt) error {
	if !receipt.valid() || !validRelayIdleID(receipt.Instance) {
		return ErrWakeConflict
	}
	return r.relayIdleOperation(ctx, "prepare", guard, receipt.RelayIdleProposal, receipt.Instance, receipt.Epoch)
}

func (r *Redis) CheckRelayIdleMember(ctx context.Context, receipt RelayIdleReceipt) error {
	return r.relayIdleMember(ctx, "check", receipt)
}
func (r *Redis) RecordRelayIdleReceipt(ctx context.Context, receipt RelayIdleReceipt) error {
	return r.relayIdleMember(ctx, "record", receipt)
}
