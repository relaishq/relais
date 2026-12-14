package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type carrierClaim struct {
	guard ControlLease
	alloc CarrierAllocation
}

// The authoritative control lease and the session receipt have separate hash
// tags. Standalone Redis can compare both in one script. Cluster must refuse
// carrier writes until it has an equivalent cross-slot fencing protocol.
func (r *Redis) SupportsCarriers() bool {
	_, cluster := r.client.(*redis.ClusterClient)
	return !cluster
}

func (r *Redis) ClaimCarrier(ctx context.Context, guard ControlLease, id string, owner OwnerID, ttl time.Duration, a CarrierAllocation) (Lease, error) {
	if !r.SupportsCarriers() {
		return Lease{}, ErrCarrierUnsupported
	}
	if guard.Holder == "" || !a.valid() {
		return Lease{}, ErrRelayTransition
	}
	return r.claimWithRetry(ctx, id, owner, ttl, &carrierClaim{guard, a})
}

func encodeCarrier(r CarrierRecord) string {
	data, _ := json.Marshal(r)
	return string(data)
}

func (r *Redis) Carrier(ctx context.Context, id string) (CarrierRecord, RelayAssignment, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var fields []interface{}
	var record CarrierRecord
	var at RelayAssignment
	err := r.retryRead(ctx, "carrier_read", func() error {
		var err error
		fields, err = r.client.HMGet(ctx, r.keys(id)[5], "carrier", "relay", "relay_gen", "relay_pending").Result()
		return err
	})
	if err != nil {
		return record, at, err
	}
	if fields[0] == nil {
		return record, at, ErrNotFound
	}
	data, ok := fields[0].(string)
	if !ok {
		return record, at, errors.New("sessionstore: malformed carrier receipt")
	}
	if err = json.Unmarshal([]byte(data), &record); err != nil {
		return record, at, err
	}
	at.Slot, _ = fields[1].(string)
	gen, _ := fields[2].(string)
	at.Generation, err = strconv.ParseUint(gen, 10, 64)
	at.Pending, _ = fields[3].(string)
	return record, at, err
}

const carrierUpdateLua = `
local t=redis.call('TIME')
local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
local c=redis.call('HMGET',KEYS[3],'holder','epoch','expires')
if c[1]~=ARGV[1] or c[2]~=ARGV[2] or tonumber(c[3])<=now then return -2 end
local receipt=redis.call('HGET',KEYS[2],'carrier')
if receipt~=ARGV[8] then return -3 end
local v=redis.call('HMGET',KEYS[1],'worker','epoch','relay','relay_gen','relay_pending','expires')
if not v[1] or tonumber(v[6])<=now then
 if ARGV[10]~='released' then return -2 end
 v=redis.call('HMGET',KEYS[2],'relay_worker','relay_epoch','relay','relay_gen','relay_pending')
end
if v[1]~=ARGV[3] or v[2]~=ARGV[4] or v[3]~=ARGV[5] or v[4]~=ARGV[6] or (v[5] or '')~=ARGV[7] then return -3 end
if ARGV[13] then
 local p=redis.call('HMGET',KEYS[1],'relay_confirmation','relay_confirmation_state','relay_episode','relay_switched','relay_switched_at','relay_retired')
 for i=1,6 do
  local default=''
  if i>=4 then default='0' end
  if (p[i] or default)~=ARGV[i+12] then return -3 end
 end
end
if ARGV[8]==ARGV[9] and ARGV[11]==ARGV[6] and ARGV[12]==ARGV[7] then return 1 end
if ARGV[10]=='released' then redis.call('HDEL',KEYS[1],'carrier_held') end
if ARGV[11]~=ARGV[6] or ARGV[12]~=ARGV[7] then
 redis.call('HSET',KEYS[1],'relay_gen',ARGV[11],'relay_pending',ARGV[12])
 redis.call('HSET',KEYS[2],'relay_gen',ARGV[11],'relay_pending',ARGV[12])
 if ARGV[7]~='' then redis.call('HSET',KEYS[1],'relay_retired',ARGV[11]) end
end
redis.call('HSET',KEYS[2],'carrier',ARGV[9])
return 1
`

var carrierUpdateScript = redis.NewScript(carrierUpdateLua)

func (r *Redis) CASCarrier(ctx context.Context, guard ControlLease, at, next RelayAssignment, from, to CarrierRecord) error {
	if !validCarrierUpdate(at, next, from, to) {
		return ErrRelayTransition
	}
	if !r.SupportsCarriers() {
		return ErrCarrierUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	keys := r.keys(from.CallID)
	args := []interface{}{guard.Holder, guard.Epoch, from.Owner.String(), from.Epoch, at.Slot, at.Generation, at.Pending, encodeCarrier(from), encodeCarrier(to), to.Release, next.Generation, next.Pending}
	if proof, ok := ctx.Value(carrierConfirmationKey{}).(RelayConfirmation); ok {
		mode, state, episode, err := encodeRelayConfirmation(proof)
		if err != nil {
			return err
		}
		args = append(args, mode, state, episode)
		args = append(args, commitArgs(proof.Commit)...)
	}
	var result int
	err := r.retryWrite(ctx, "carrier_update", func() error {
		var err error
		result, err = carrierUpdateScript.Run(ctx, r.client, []string{keys[0], keys[5], r.controlKey()}, args...).Int()
		return err
	})
	if err != nil {
		return classify("carrier_update", err)
	}
	switch result {
	case 1:
		return nil
	case -2:
		return ErrLeaseLost
	case -3:
		return ErrRelayConflict
	}
	return fmt.Errorf("sessionstore: unexpected carrier update result %d", result)
}
