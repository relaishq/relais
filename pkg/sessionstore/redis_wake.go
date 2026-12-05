package sessionstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/relaishq/relais/pkg/storage"
)

// Both keys are in the deployment's {control} slot. Keep wake rows out of
// the control journal's size limit. Generation outlives all reservations:
// only the final idle decision may retire a generation (ADR 0017 section 3).
const wakeLua = `
local op = ARGV[1]
local clock = redis.call('TIME')
local now = tonumber(clock[1])*1000 + math.floor(tonumber(clock[2])/1000)
if op ~= 'reserve' then
 local lease = redis.call('HMGET',KEYS[2],'holder','epoch','expires')
 if ARGV[2] == '' or lease[1] ~= ARGV[2] or lease[2] ~= ARGV[3] or tonumber(lease[3]) <= now then
  return {'lease_lost'}
 end
end

local function live(field, value)
 if not value then return nil end
 local row = cjson.decode(value)
 if not row.dispatched and row.expires <= now then
  redis.call('HDEL',KEYS[1],field)
  return nil
 end
 return row
end

local field = 'request:'..ARGV[4]
if op == 'reserve' or op == 'list' then
 -- The hash contains at most the pending quota plus one generation field.
 local rows = redis.call('HGETALL',KEYS[1])
 local pending = {'ok'}
 local count = 0
 for i=1,#rows,2 do
  if rows[i] ~= 'generation' and live(rows[i],rows[i+1]) then
   count = count + 1
   if op == 'list' then table.insert(pending,rows[i+1]) end
  end
 end
 if op == 'list' then return pending end
 local value = redis.call('HGET',KEYS[1],field)
 if value then
  if cjson.decode(value).digest ~= ARGV[5] then return {'conflict'} end
  return {'ok',value}
 end
 if count >= tonumber(ARGV[9]) then return {'capacity'} end
 redis.call('HSETNX',KEYS[1],'generation',ARGV[6])
 local row = {id=ARGV[4],generation=redis.call('HGET',KEYS[1],'generation'),
  attempt=ARGV[7],digest=ARGV[5],expires=now+tonumber(ARGV[8]),dispatched=false}
 value = cjson.encode(row)
 redis.call('HSET',KEYS[1],field,value)
 return {'ok',value}
end

local row = live(field,redis.call('HGET',KEYS[1],field))
if not row or row.generation ~= ARGV[5] or row.attempt ~= ARGV[6] then return {'expired'} end
if op == 'settle' then
 if row.dispatched ~= (ARGV[7] == 'true') then return {'conflict'} end
 redis.call('HDEL',KEYS[1],field)
elseif op == 'dispatch' then
 if row.dispatched then return {'dispatched'} end
 row.dispatched = true
 local value = cjson.encode(row)
 redis.call('HSET',KEYS[1],field,value)
 return {'ok',value}
else return {'invalid'} end
return {'ok'}
`

var wakeScript = redis.NewScript(wakeLua)

func (r *Redis) wakeKeys(op string) []string {
	key := r.controlKey()
	keys := []string{key + ":wake"}
	if op != "reserve" {
		keys = append(keys, key)
	}
	return keys
}

func (r *Redis) wakeOperation(ctx context.Context, op string, lease ControlLease, id string, extra ...any) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	args := append([]any{op, lease.Holder, strconv.FormatUint(lease.Epoch, 10), id}, extra...)
	reply, err := wakeScript.Run(ctx, r.client, r.wakeKeys(op), args...).StringSlice()
	if err != nil {
		return nil, classify("wake_"+op, err)
	}
	if len(reply) != 0 {
		switch reply[0] {
		case "ok":
			return reply[1:], nil
		case "lease_lost":
			return nil, ErrLeaseLost
		case "expired":
			return nil, ErrWakeExpired
		case "dispatched":
			return nil, ErrWakeDispatched
		case "capacity":
			return nil, ErrWakeCapacity
		case "conflict":
			return nil, ErrWakeConflict
		}
	}
	return nil, errors.New("sessionstore: invalid wake reply")
}

func (r *Redis) ReserveWake(ctx context.Context, req WakeRequest, ttl time.Duration) (WakeReservation, error) {
	if err := req.validate(ttl); err != nil {
		return WakeReservation{}, err
	}
	return decodeWakeReservation(r.wakeOperation(ctx, "reserve", ControlLease{}, req.ID, hex.EncodeToString(req.Digest[:]), rand.Text(), rand.Text(), ttl.Milliseconds(), MaxWakeReservations))
}

func decodeWakeReservation(reply []string, err error) (WakeReservation, error) {
	if err != nil {
		return WakeReservation{}, err
	}
	if len(reply) != 1 {
		return WakeReservation{}, errors.New("sessionstore: missing wake reservation")
	}
	var res WakeReservation
	err = json.Unmarshal([]byte(reply[0]), &res)
	return res, err
}

func (r *Redis) PendingWakes(ctx context.Context, lease ControlLease) ([]WakeReservation, error) {
	reply, err := r.wakeOperation(ctx, "list", lease, "")
	if err != nil {
		return nil, err
	}
	out := make([]WakeReservation, len(reply))
	for i, raw := range reply {
		if err := json.Unmarshal([]byte(raw), &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *Redis) MarkWakeDispatched(ctx context.Context, lease ControlLease, res WakeReservation) (WakeReservation, error) {
	return decodeWakeReservation(r.wakeOperation(ctx, "dispatch", lease, res.RequestID, res.Generation, res.Attempt))
}

func (r *Redis) SettleWake(ctx context.Context, lease ControlLease, res WakeReservation) error {
	_, err := r.wakeOperation(ctx, "settle", lease, res.RequestID, res.Generation, res.Attempt, strconv.FormatBool(res.Dispatched))
	return err
}

// RedisWakeIngress is the trusted activation service's pre-lease store client.
// It needs a store connection but no snapshot keys. It exposes only reserve
// and close; dispatch and settlement belong to the controller's lease.
type RedisWakeIngress struct{ store *Redis }

func NewRedisWakeIngress(ctx context.Context, cfg storage.RedisConfig) (*RedisWakeIngress, error) {
	store, err := newKeylessRedis(ctx, cfg, "wake_ingress")
	if err != nil {
		return nil, err
	}
	return &RedisWakeIngress{store: store}, nil
}

func (r *RedisWakeIngress) ReserveWake(ctx context.Context, req WakeRequest, ttl time.Duration) (WakeReservation, error) {
	return r.store.ReserveWake(ctx, req, ttl)
}

func (r *RedisWakeIngress) Close() error { return r.store.Close() }
