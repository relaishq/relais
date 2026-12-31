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

// All three admission paths use the same wake hash. Use the ingress's existing
// HGET/HSET permissions. Integer formatting is exact within Lua's safe range.
const idleAdmissionLua = `
local function admit(key)
 local seq = redis.call('HGET',key,'sequence')
 if seq then
  assert(tonumber(seq)<9007199254740991,'idle sequence exhausted')
  redis.call('HSET',key,'sequence',string.format('%.0f',tonumber(seq)+1),'proposed','0')
 end
end
`

// Wake rows and control share a deployment slot. Only the final idle decision
// may retire the desired generation (ADR 0017 section 3).
const wakeLua = usageWriterLua + idleAdmissionLua + `
-- Common header: operation, control holder, epoch, request ID. Each operation
-- names the remaining arguments where it consumes them.
local OPERANDS, AFTER_PAYLOAD = 5, 8
local op, holder, epoch, id = unpack(ARGV)
local clock = redis.call('TIME')
local now = tonumber(clock[1])*1000 + math.floor(tonumber(clock[2])/1000)
local usageWidth
if op ~= 'reserve' and op ~= 'abandon' and op ~= 'supervise' then
 local lease = redis.call('HMGET',KEYS[2],'holder','epoch','expires','usage_width')
 usageWidth=lease[4]
 if holder == '' or lease[1] ~= holder or lease[2] ~= epoch or tonumber(lease[3]) <= now then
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

if op=='worker_idle' then
 local gate=redis.call('HMGET',KEYS[1],'generation','sequence','proposed')
 local field='record:idle-worker:'..id
 local prior=redis.call('HGET',KEYS[2],field) or ''
 if gate[1]~=ARGV[5] or (ARGV[7]=='1' and gate[2]~=ARGV[6]) or gate[3]~=ARGV[7] or prior~=ARGV[8] then return {'conflict'} end
 if prior==ARGV[9] then return {'ok'} end
 local marker='worker:'..id
 if ARGV[9]=='' then
  if not redis.acl_check_cmd('HDEL',KEYS[3],marker) then return redis.error_reply('NOPERM worker retirement fence') end
  redis.call('HDEL',KEYS[2],field)
  redis.call('HDEL',KEYS[3],marker)
 else
  if prior=='' and redis.call('HLEN',KEYS[2])>=tonumber(ARGV[10])+(usageWidth and 4 or 3) then return {'control_limit'} end
  if not redis.acl_check_cmd('HSET',KEYS[2],field,ARGV[9]) then return redis.error_reply('NOPERM worker retirement record') end
  redis.call('HSET',KEYS[3],marker,ARGV[6])
  redis.call('HSET',KEYS[2],field,ARGV[9])
 end
 return {'ok'}
end
if op=='withdraw_idle' then
 local gate=redis.call('HMGET',KEYS[1],'generation','sequence','proposed')
 if gate[1]==ARGV[5] and gate[2]==ARGV[6] and gate[3]=='1' then admit(KEYS[1]) end
 return {'ok'}
end
local field = 'request:'..id
local idle = op == 'observe_idle' or op == 'propose_idle' or op == 'commit_idle'
if op=='queue_retirement' and redis.call('HLEN',KEYS[3])==0 then return {'ok'} end
if idle or op == 'reserve' or op == 'queue_retirement' or op == 'list' or op == 'supervise' then
 -- Only request rows consume the pending quota.
 local rows = redis.call('HGETALL',KEYS[1])
 local pending = {'ok'}
 local count = 0
 for i=1,#rows,2 do
  if rows[i] ~= 'generation' and rows[i] ~= 'sequence' and rows[i] ~= 'proposed' and rows[i] ~= 'proposer' and live(rows[i],rows[i+1]) then
   count = count + 1
   if op == 'list' then table.insert(pending,rows[i+1]) end
  end
 end
 if idle then
  local gate=redis.call('HMGET',KEYS[1],'generation','sequence','proposed','proposer')
  local busy=count>0 or redis.call('HLEN',KEYS[3])>0 or redis.call('HLEN',KEYS[4])>0
  if op=='observe_idle' then
   if not gate[2] then
    gate={gate[1] or ARGV[5],'1','0'}
    redis.call('HSET',KEYS[1],'generation',gate[1],'sequence',gate[2],'proposed',gate[3])
   elseif not gate[1] then
    -- A committed stop retired this generation. Only a reservation installs the next.
    return {'retired'}
   end
   return {'ok',gate[1],gate[2],gate[3],busy and '1' or '0',tostring(now),gate[4] or '0'}
  end
  if op=='commit_idle' then
   -- generation(5), sequence(6), primary-clock cutoff(7), forwarder instances(8)
   if busy or gate[1]~=ARGV[5] or gate[2]~=ARGV[6] or gate[3]~='1' or gate[4]~=epoch or now>=tonumber(ARGV[7]) then return {'ok','0'} end
   local function retired(name)
    local raw=redis.call('HGET',KEYS[2],'record:idle-worker:'..name)
    if not raw then return false end
    local r=cjson.decode(raw)
    return r.confirmed==true and type(r.target)=='table' and r.target.generation==ARGV[5] and string.format('%.0f',r.target.sequence or 0)==ARGV[6]
   end
   -- Every saved worker registration has a confirmed stop for this proposal.
   local records=redis.call('HKEYS',KEYS[2])
   for _,field in ipairs(records) do
    local name=string.match(field,'^record:worker:(.+)$')
    if name and not retired(name) then return {'ok','0'} end
   end
   -- Every frozen relay slot of this proposal is released after all receipts joined.
   local header=redis.call('HMGET',KEYS[6],'generation','sequence')
   local rows=redis.call('HGETALL',KEYS[6])
   local released={}
   for i=1,#rows,2 do
    local slot=string.match(rows[i],'^roster:(.+)$')
    if slot then
     if header[1]~=ARGV[5] or header[2]~=ARGV[6] then return {'ok','0'} end
     local state=cjson.decode(redis.call('HGET',KEYS[6],'state:'..slot) or '{}')
     if state.released~=true then return {'ok','0'} end
     released[slot]=cjson.decode(rows[i+1])
    end
   end
   for _,id in ipairs(cjson.decode(ARGV[8])) do
    local found=false
    for _,roster in pairs(released) do
     if roster[id] and roster[id]~='0' then found=true end
    end
    if not found then return {'ok','0'} end
   end
   -- Every stop target has its receipt. Relaunch evidence means a member runs again.
   local fences=redis.call('HGETALL',KEYS[5])
   for i=1,#fences,2 do
    local worker=string.match(fences[i],'^worker:(.+)$')
    local slot=string.match(fences[i],'^relay:(.+)$')
    if worker then
     if not retired(worker) then return {'ok','0'} end
    elseif slot and released[slot] then
     for id,e in pairs(cjson.decode(fences[i+1])) do
      if released[slot][id]~=e then return {'ok','0'} end
     end
    else return {'ok','0'} end
   end
   redis.call('HDEL',KEYS[1],'generation')
   admit(KEYS[1])
   redis.call('HSET',KEYS[2],'holder','','expires','0')
   return {'ok','1'}
  end
  if (gate[3]~='1' and redis.call('HLEN',KEYS[5])>0) or busy or gate[1]~=ARGV[5] or gate[2]~=ARGV[6] or now<tonumber(ARGV[7]) or now>=tonumber(ARGV[8]) then return {'ok','0'} end
  redis.call('HSET',KEYS[1],'proposed','1','proposer',epoch)
  return {'ok','1'}
 end
 if op == 'list' then return pending end
 if op == 'supervise' then return {'ok',redis.call('HGET',KEYS[1],'generation') or ''} end
 local digest, generation, attempt, ttl, limit = unpack(ARGV,OPERANDS)
 local value = redis.call('HGET',KEYS[1],field)
 local row=value and cjson.decode(value)
 if op=='queue_retirement' and ARGV[11]~='' and (not row or row.attempt~=ARGV[11] or row.generation~=ARGV[10]) then return {'expired'} end
 if row then
  if row.digest ~= digest then return {'conflict'} end
  return {'ok',value}
 end
 if count >= tonumber(limit) then return {'capacity'} end
 admit(KEYS[1])
 redis.call('HSETNX',KEYS[1],'generation',generation)
 local row = {id=id,generation=redis.call('HGET',KEYS[1],'generation'),
  attempt=attempt,digest=digest,expires=now+tonumber(ttl),dispatched=false}
 value = cjson.encode(row)
 redis.call('HSET',KEYS[1],field,value)
 return {'ok',value}
end

if op == 'public_answer' then
 local answer = redis.call('GET',KEYS[3])
 if not answer then return {'expired'} end
 return {'ok',answer}
end
local raw = redis.call('HGET',KEYS[1],field)
if op == 'abandon' then
 local generation, attempt = unpack(ARGV,OPERANDS)
 if not raw then return {'expired'} end
 local row = cjson.decode(raw)
 if row.generation ~= generation or row.attempt ~= attempt then return {'expired'} end
 if row.dispatched then return {'dispatched'} end
 redis.call('HDEL',KEYS[1],field)
 return {'ok'}
end
local row = live(field,raw)
local record = 'record:'..id
local journal = KEYS[3]
if op == 'create_record' then
 local binding, carrier = unpack(ARGV,OPERANDS)
 if row and binding ~= '' and row.digest ~= binding then return {'conflict'} end
 local intent=redis.call('HGET',journal,record)
 if not intent and binding~='' and redis.call('HLEN',KEYS[4])>0 and not (carrier=='1' and row) then return {'fenced'} end
 return {'ok',intent or '',row and raw or ''}
end
local generation, attempt, payload = unpack(ARGV,OPERANDS)
-- An empty generation identifies a warm journal operation. It has no wake row.
local warm = generation == '' and attempt == '' and (op == 'begin_create' or op == 'public_create')
if not warm and (not row or row.generation ~= generation or row.attempt ~= attempt) then
 if op == 'finish_create' and redis.call('HGET',journal,record) == payload then return {'ok'} end
 return {'expired'}
end
if op == 'begin_create' then
 local binding, limit, liveLimit, cleanupLimit, carrier, prior = unpack(ARGV,AFTER_PAYLOAD)
 if (warm and row) or (not warm and (row.dispatched or row.digest ~= binding)) or (redis.call('HGET',journal,record) or '') ~= prior or redis.call('HEXISTS',KEYS[5],'pending:'..id) == 1 then return {'conflict'} end
 local members,cleanups=KEYS[5],KEYS[4]
 local count=redis.call('HLEN',members)
 if count+redis.call('HLEN',cleanups) >= tonumber(cleanupLimit) or count >= tonumber(liveLimit) or (prior=='' and redis.call('HLEN',journal) >= tonumber(limit)) then return {'control_limit'} end
 -- A cold carrier uses no retired participant, unless its own worker is one.
 if redis.call('HLEN',KEYS[6])>0 and (warm or carrier=='' or redis.call('HEXISTS',KEYS[6],'worker:'..carrier)==1) then return {'fenced'} end
 if not redis.acl_check_cmd('HSET',members,'pending:'..id,'') then return redis.error_reply('NOPERM membership reservation') end
 admit(KEYS[1])
 if not warm then
  row.dispatched = true
  redis.call('HSET',KEYS[1],field,cjson.encode(row))
 end
 local saved = redis.pcall('HSET',journal,record,payload)
 if type(saved) == 'table' and saved.err then
  if not warm then redis.call('HSET',KEYS[1],field,raw) end
  return saved
 end
 redis.call('HSET',members,'pending:'..id,'')
elseif op == 'public_create' or op == 'finish_create' then
 local hasUsage=(op=='public_create' and #KEYS==6) or (op=='finish_create' and #KEYS==5)
 local members=KEYS[hasUsage and #KEYS-1 or #KEYS]
 local prior = redis.call('HGET',journal,record)
 if (not warm and not row.dispatched) or not prior then return {'conflict'} end
 local next, final = payload, true
 local pending='pending:'..id
 local reserved=redis.call('HEXISTS',members,pending)
 local member, worker = ARGV[#ARGV-1], ARGV[#ARGV]
 if reserved==1 and (not redis.acl_check_cmd('HDEL',members,pending) or (member~='' and not redis.acl_check_cmd('HSET',members,member,worker))) then return redis.error_reply('NOPERM membership decision') end
 if reserved==1 and member~='' and usageWidth and not hasUsage then return redis.error_reply('usage journal required for admission') end
 local recordUsage
 if reserved==1 and member~='' then recordUsage=usage_change(hasUsage and KEYS[#KEYS],nil,member,now,usageWidth) end
 if op == 'public_create' then
  local decision, terminal, answer, expiry = unpack(ARGV,AFTER_PAYLOAD)
  if prior ~= payload then return {'conflict'} end
  if answer ~= '' then
   if tonumber(expiry) <= now then return {'expired'} end
   redis.call('SET',KEYS[4],answer,'PX',tonumber(expiry)-now)
  end
  next, final = decision, terminal == '1'
 end
 redis.call('HSET',journal,record,next)
 if final and not warm then
  local removed = redis.pcall('HDEL',KEYS[1],field)
  if type(removed) == 'table' and removed.err then redis.call('HSET',journal,record,prior); return removed end
 end
 if (final or member~='') and reserved==1 then
  if member~='' then redis.call('HSET',members,member,worker); recordUsage() end
  redis.call('HDEL',members,pending)
 end
elseif op == 'settle' then
 if row.dispatched ~= (payload == 'true') then return {'conflict'} end
 redis.call('HDEL',KEYS[1],field)
elseif op == 'dispatch' then
 if row.dispatched then return {'dispatched'} end
 if redis.call('HLEN',KEYS[3])>0 then return {'fenced'} end
 row.dispatched = true
 local value = cjson.encode(row)
 redis.call('HSET',KEYS[1],field,value)
 return {'ok',value}
else return {'invalid'} end
return {'ok'}
`

var wakeScript = redis.NewScript(wakeLua)

func (r *Redis) wakeKeys(op, id string) []string {
	key := r.controlKey()
	keys := []string{key + ":wake"}
	if op != "reserve" && op != "abandon" && op != "supervise" {
		keys = append(keys, key)
	}
	switch op {
	case "observe_idle", "propose_idle", "commit_idle":
		keys = append(keys, r.liveKey(), r.cleanupRecordsKey())
	case "begin_create", "finish_create", "public_create", "create_record":
		keys = append(keys, r.createRecordsKey())
	}
	if op == "public_create" || op == "public_answer" {
		keys = append(keys, r.controlKey()+":answer:"+id)
	}
	if op == "begin_create" || op == "finish_create" || op == "public_create" {
		if op == "begin_create" {
			keys = append(keys, r.cleanupRecordsKey())
		}
		keys = append(keys, r.liveKey())
	}
	if r.windowMS.Load() > 0 && (op == "public_create" || op == "finish_create") {
		keys = append(keys, r.usageKey())
	}
	switch op {
	case "begin_create", "dispatch", "worker_idle", "create_record", "propose_idle", "queue_retirement":
		keys = append(keys, r.retirementKey())
	case "commit_idle":
		keys = append(keys, r.retirementKey(), r.controlKey()+":idle-relays")
	}
	return keys
}

func (r *Redis) wakeOperation(ctx context.Context, op string, lease ControlLease, id string, extra ...any) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	args := append([]any{op, lease.Holder, strconv.FormatUint(lease.Epoch, 10), id}, extra...)
	keys := r.wakeKeys(op, id)
	reply, err := wakeScript.Run(ctx, r.client, keys, args...).StringSlice()
	if err != nil && (op == "reserve" || op == "supervise") && ctx.Err() == nil {
		reply, err = r.retryWakeIngress(ctx, err, keys, args)
	}
	if err != nil {
		return nil, classify("wake_"+op, err)
	}
	if len(reply) != 0 {
		switch reply[0] {
		case "ok":
			return reply[1:], nil
		case "fenced":
			return nil, ErrDispatchFenced
		case "lease_lost":
			return nil, ErrLeaseLost
		case "retired":
			return nil, ErrIdleCommitted
		case "expired":
			return nil, ErrWakeExpired
		case "dispatched":
			return nil, ErrWakeDispatched
		case "control_limit":
			return nil, ErrControlLimit
		case "capacity":
			return nil, ErrWakeCapacity
		case "conflict":
			return nil, ErrWakeConflict
		}
	}
	return nil, errors.New("sessionstore: invalid wake reply")
}

// A failed dial proves the script did not run. Retry with the same reservation
// IDs and deadline, letting the normal client route the script. MOVED does not
// come here: redisMovedHook has already repeated the refused command once.
func (r *Redis) retryWakeIngress(ctx context.Context, cause error, keys []string, args []any) ([]string, error) {
	if !storage.IsRedisDialError(cause) {
		return nil, cause
	}
	if cluster, ok := r.client.(*redis.ClusterClient); ok {
		// ForEachMaster reloads the slot map synchronously. ReloadState only schedules a refresh.
		if err := cluster.ForEachMaster(ctx, func(context.Context, *redis.Client) error { return nil }); err != nil {
			return nil, err
		}
	}
	return wakeScript.Run(ctx, r.client, keys, args...).StringSlice()
}

func (r *Redis) ReserveWake(ctx context.Context, req WakeRequest, ttl time.Duration) (WakeReservation, error) {
	if err := req.validate(ttl); err != nil {
		return WakeReservation{}, err
	}
	return decodeWakeReservation(r.wakeOperation(ctx, "reserve", ControlLease{}, req.ID, hex.EncodeToString(req.Digest[:]), rand.Text(), rand.Text(), ttl.Milliseconds(), MaxWakeReservations))
}

func (r *Redis) QueueRetirementWake(ctx context.Context, guard ControlLease, req WakeRequest, prior WakeReservation, ttl time.Duration) error {
	if err := req.validateQueued(prior, ttl); err != nil {
		return err
	}
	_, err := r.wakeOperation(ctx, "queue_retirement", guard, req.ID, hex.EncodeToString(req.Digest[:]), rand.Text(), rand.Text(), ttl.Milliseconds(), MaxWakeReservations, prior.Generation, prior.Attempt)
	return err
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

func (r *Redis) BeginWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding string, data json.RawMessage) error {
	return r.ReplaceWakeCreate(ctx, lease, res, binding, nil, data)
}

func (r *Redis) ReplaceWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, binding string, prior, data json.RawMessage) error {
	if !validWakeRecord(res.RequestID, data) {
		return ErrControlLimit
	}
	_, err := r.wakeOperation(ctx, "begin_create", lease, res.RequestID, res.Generation, res.Attempt, string(data), binding, MaxCreateRecords, MaxLiveRecords, MaxCleanupRecords, carrierWorker(data), string(prior))
	return err
}

func (r *Redis) FinishWakeCreate(ctx context.Context, lease ControlLease, res WakeReservation, data json.RawMessage) error {
	if !validWakeRecord(res.RequestID, data) {
		return ErrControlLimit
	}
	_, err := r.wakeOperation(ctx, "finish_create", lease, res.RequestID, res.Generation, res.Attempt, string(data), liveField(membershipChange(ctx).admit), membershipChange(ctx).admit.Worker.String())
	return err
}

// RedisWakeIngress is the trusted activation service's pre-lease store client.
// It manages undispatched reservations, reads the desired generation and checks
// whether a create was recorded. Dispatch and settlement require the control lease.
type RedisWakeIngress struct{ store *Redis }

func NewRedisWakeIngress(ctx context.Context, cfg storage.RedisConfig) (*RedisWakeIngress, error) {
	store, err := newKeylessRedis(ctx, cfg, "wake_ingress")
	if err != nil {
		return nil, err
	}
	// Idle activation must send no store commands. Cluster routing still
	// refreshes on commands and failed dials. Other clients keep their timer.
	store.stopRefresh()
	return &RedisWakeIngress{store: store}, nil
}

func (r *RedisWakeIngress) ReserveWake(ctx context.Context, req WakeRequest, ttl time.Duration) (WakeReservation, error) {
	return r.store.ReserveWake(ctx, req, ttl)
}

func (r *Redis) AbandonWake(ctx context.Context, res WakeReservation) error {
	_, err := r.wakeOperation(ctx, "abandon", ControlLease{}, res.RequestID, res.Generation, res.Attempt)
	return err
}

// The ingress credential can test a single journal field for existence.
// It needs no read or write access to the field contents or the answer keys.
func (r *RedisWakeIngress) CreateRecorded(ctx context.Context, key string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	return r.store.client.HExists(ctx, r.store.createRecordsKey(), "record:"+key).Result()
}

func (r *RedisWakeIngress) AbandonWake(ctx context.Context, res WakeReservation) error {
	return r.store.AbandonWake(ctx, res)
}

// DesiredGeneration reads the same primary and field that ReserveWake installs.
// No reservation count or control readiness observation can retire that field.
func (r *RedisWakeIngress) DesiredGeneration(ctx context.Context) (string, error) {
	reply, err := r.store.wakeOperation(ctx, "supervise", ControlLease{}, "")
	if err != nil {
		return "", err
	}
	if len(reply) != 1 {
		return "", errors.New("sessionstore: missing desired generation")
	}
	return reply[0], nil
}

// WorkerLaunchGeneration samples the primary without reserving or withdrawing idle.
// A queued service-manager start rechecks this gate after the prior process exits.
func (r *RedisWakeIngress) WorkerLaunchGeneration(ctx context.Context) (string, error) {
	store := r.store
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var fields []any
	err := store.retryRead(ctx, "worker_launch", func() error {
		var err error
		fields, err = store.client.HMGet(ctx, store.controlKey()+":wake", "generation", "proposed").Result()
		return err
	})
	if err != nil {
		return "", err
	}
	if fields[0] == nil || fields[1] == "1" {
		return "", nil
	}
	gen, ok := fields[0].(string)
	if !ok || gen == "" || fields[1] != nil && fields[1] != "0" {
		return "", errors.New("sessionstore: invalid worker launch gate")
	}
	return gen, nil
}

// WakeState reads the primary without reserving, pruning or withdrawing idle.
// Only the idle commit removes the generation. It then closes the proposal, so
// an open proposal without a generation is an interrupted commit.
func (r *RedisWakeIngress) WakeState(ctx context.Context) (generation string, committedIdle bool, err error) {
	store := r.store
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	var fields []any
	err = store.retryRead(ctx, "wake_state", func() error {
		var err error
		fields, err = store.client.HMGet(ctx, store.controlKey()+":wake", "generation", "sequence", "proposed").Result()
		return err
	})
	if err != nil {
		return "", false, err
	}
	generation, _ = fields[0].(string)
	return generation, fields[0] == nil && fields[1] != nil && fields[2] == "0", nil
}

func (r *RedisWakeIngress) Close() error { return r.store.Close() }
