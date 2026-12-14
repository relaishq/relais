package sessionstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// All global coordination fits one persistent hash. TIME is evaluated on its
// primary. Only numeric millisecond timestamps are ordered; epochs are strings.
const controlLeaseLua = usageWriterLua + idleAdmissionLua + `
local op,holder,epoch,ttl=ARGV[1],ARGV[2],ARGV[3],tonumber(ARGV[4])
local t=redis.call('TIME'); local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
local c=redis.call('HMGET',KEYS[1],'holder','epoch','expires','usage_width')
local live=c[1] and c[1]~='' and tonumber(c[3])>now
local function reply() return {1,c[1],c[2],c[3]} end
if op=='route_authority' then
 if (not c[2] and epoch=='0') or (live and c[2]==epoch) then return {1} end
 return {2}
end
if op=='claim' then
 if c[4] and c[4]~=ARGV[5] then return {6} end
 if KEYS[2] and not c[4] and (not live or c[1]==holder) then
  local key=KEYS[2]
  if not redis.acl_check_cmd('HSET',KEYS[1],'usage_width',ARGV[5]) or not redis.acl_check_cmd('HINCRBY',KEYS[1],'epoch',1) then return redis.error_reply('NOPERM usage initialization') end
  local prior=redis.call('HLEN',key)>0
  redis.call('HSET',key,'width',ARGV[5],'origin',now,'last',now,'seq',0,'active',0)
  if c[2] or prior then redis.call('HSET',key,'uncertain',1) end
  redis.call('HSET',KEYS[1],'usage_width',ARGV[5])
 end
 if live then
  if c[1]==holder then
   c[3]=string.format('%.0f',now+ttl); redis.call('HSET',KEYS[1],'expires',c[3]); return reply()
  end
  return {0}
 end
 redis.call('HINCRBY',KEYS[1],'epoch',1)
 c={holder,redis.call('HGET',KEYS[1],'epoch'),string.format('%.0f',now+ttl)}
 redis.call('HSET',KEYS[1],'holder',holder,'expires',c[3]); return reply()
end
if not live or c[1]~=holder or c[2]~=epoch then return {2} end
if op=='renew' then
 c[3]=string.format('%.0f',now+ttl); redis.call('HSET',KEYS[1],'expires',c[3]); return reply()
elseif op=='release' then redis.call('HSET',KEYS[1],'holder','','expires','0'); return {1}
elseif op=='records' then return {1,redis.call('HGETALL',KEYS[1]),redis.call('HGETALL',KEYS[2])}
elseif op=='has_live' then return {1,redis.call('HGET',KEYS[2],ARGV[5])==ARGV[6] and 1 or 0}
elseif op=='replace_live' then
 if c[4] and not KEYS[3] then return {6} end
 if redis.call('HGET',KEYS[2],ARGV[5])==ARGV[6] then
  if not redis.acl_check_cmd('HDEL',KEYS[2],ARGV[5]) then return redis.error_reply('NOPERM replacement') end
  local record=usage_change(KEYS[3],ARGV[5],ARGV[7],now,c[4])
  redis.call('HSET',KEYS[2],ARGV[7],ARGV[8]); redis.call('HDEL',KEYS[2],ARGV[5]); record()
 end
 return {1}
elseif op=='members' or op=='cleanups' then return {1,redis.call('HGETALL',KEYS[2])}
elseif op=='retire_worker' then
 redis.call('HDEL',KEYS[1],'record:worker:'..ARGV[5],'record:drain:'..ARGV[5]); return {1}
elseif op=='put' or op=='put_cleanup' then
 local field='record:'..ARGV[5]
 local journal = KEYS[2] or KEYS[1]
 local overhead = KEYS[2] and 0 or (c[4] and 4 or 3)
 local payload=ARGV[6]
 local exists=redis.call('HEXISTS',journal,field)==1
 if payload~='' and not exists and redis.call('HLEN',journal)>=tonumber(ARGV[7])+overhead then return {3} end
 local function write()
  if payload=='' then redis.call('HDEL',journal,field) else redis.call('HSET',journal,field,payload) end
 end
 if not KEYS[3] then write(); return {1} end
 local members=KEYS[3]
 if op=='put_cleanup' then
  local remove={}
  for i=8,10,2 do
   if ARGV[i]~='' and ARGV[i]~=remove[1] and redis.call('HGET',members,ARGV[i])==ARGV[i+1] then table.insert(remove,ARGV[i]) end
  end
  if #remove==0 and not exists and payload~='' and redis.call('HLEN',members)+redis.call('HLEN',journal)>=tonumber(ARGV[7]) then return {3} end
  if #remove>0 and not redis.acl_check_cmd('HDEL',members,unpack(remove)) then return redis.error_reply('NOPERM retirement') end
  if #remove>0 and c[4] and #KEYS<4 then return {6} end
  local changes={}
  for i,f in ipairs(remove) do changes[i]=usage_change(#KEYS>3 and KEYS[#KEYS],f,nil,now,c[4],i-1) end
  -- Preserve an existing two-tenure obligation on a single-tenure retry.
  if not exists or payload=='' or ARGV[8]=='' or ARGV[10]~='' then write() end
  if #remove>0 then redis.call('HDEL',members,unpack(remove)) end
  for _,record in ipairs(changes) do record() end
  return {1}
 end
 local pending='pending:'..ARGV[5]
 local reserved=redis.call('HEXISTS',members,pending)==1
 if ARGV[8]=='1' then
  if exists or reserved then return {5} end
  local count=redis.call('HLEN',members)
  if count>=tonumber(ARGV[11]) or count+redis.call('HLEN',KEYS[4])>=tonumber(ARGV[12]) then return {3} end
  if not redis.acl_check_cmd('HSET',members,pending,'') then return redis.error_reply('NOPERM reservation') end
  if redis.call('HLEN',KEYS[6])>0 then return {7} end
  admit(KEYS[5])
  write()
  redis.call('HSET',members,pending,'')
 elseif reserved then
  if not redis.acl_check_cmd('HDEL',members,pending) or (ARGV[9]~='' and not redis.acl_check_cmd('HSET',members,ARGV[9],ARGV[10])) then return redis.error_reply('NOPERM promotion') end
  if ARGV[9]~='' and c[4] and #KEYS<4 then return {6} end
  local record
  if ARGV[9]~='' then record=usage_change(#KEYS>3 and KEYS[#KEYS],nil,ARGV[9],now,c[4]) end
  write()
  if record then redis.call('HSET',members,ARGV[9],ARGV[10]); record() end
  redis.call('HDEL',members,pending)
 else write() end
 return {1}
end
return {4}
`

// The body and candidate are opaque JSON bytes to Lua, so uint64 epochs never
// pass through cjson/float conversion. Token checks fence delayed journal writes.
const controlIntentLua = `
local op,token=ARGV[1],ARGV[2]
local current=redis.call('HGET',KEYS[1],'token')
if op=='get' then return redis.call('HMGET',KEYS[1],'body','candidate') end
if op=='put' then
 if current and current~=token then return 0 end
 redis.call('HSET',KEYS[1],'token',token,'body',ARGV[3]); return 1
end
if current and current~=token then return 0 end
if op=='delete' then redis.call('DEL',KEYS[1]); return 1 end
if not current then return 0 end
if op=='candidate' then redis.call('HSET',KEYS[1],'candidate',ARGV[3]); return 1 end
return 0
`

var controlLeaseScript = redis.NewScript(controlLeaseLua)
var controlIntentScript = redis.NewScript(controlIntentLua)

func (r *Redis) controlKey() string        { return r.prefix + "control:{control}" }
func (r *Redis) retirementKey() string     { return r.controlKey() + ":retirement" }
func (r *Redis) createRecordsKey() string  { return r.controlKey() + ":creates" }
func (r *Redis) cleanupRecordsKey() string { return r.controlKey() + ":cleanups" }
func (r *Redis) liveKey() string           { return r.controlKey() + ":live" }
func (r *Redis) intentKey(id string) string {
	return strings.Replace(r.keys(id)[0], r.prefix+"lease:", r.prefix+"control-intent:", 1)
}
func (r *Redis) controlOperation(ctx context.Context, op string, lease ControlLease, ttl time.Duration, extra ...interface{}) ([]interface{}, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	args := []interface{}{op, lease.Holder, strconv.FormatUint(lease.Epoch, 10), ttl.Milliseconds()}
	args = append(args, extra...)
	keys := []string{r.controlKey()}
	if op == "records" || op == "put" && strings.HasPrefix(extra[0].(string), "create:") {
		keys = append(keys, r.createRecordsKey())
	} else if op == "cleanups" || op == "put_cleanup" {
		keys = append(keys, r.cleanupRecordsKey())
	}
	if op == "has_live" || op == "replace_live" || op == "members" || op == "put_cleanup" || op == "put" && len(keys) == 2 {
		keys = append(keys, r.liveKey())
	}
	if op == "put" && len(keys) == 3 && extra[3] == true {
		keys = append(keys, r.cleanupRecordsKey(), r.controlKey()+":wake", r.retirementKey())
	}
	if width := r.windowMS.Load(); width > 0 {
		switch {
		case op == "claim":
			args = append(args, width)
			keys = append(keys, r.usageKey())
		case op == "replace_live" || op == "put_cleanup" || op == "put" && len(keys) == 3 && extra[4] != "":
			keys = append(keys, r.usageKey())
		}
	}
	reply, err := controlLeaseScript.Run(ctx, r.client, keys, args...).Slice()
	if err != nil {
		return nil, classify("control_"+op, err)
	}
	if len(reply) == 0 {
		return nil, errors.New("sessionstore: empty control reply")
	}
	switch reply[0] {
	case int64(0):
		return nil, ErrLeaseHeld
	case int64(2):
		return nil, ErrLeaseLost
	case int64(7):
		return nil, ErrDispatchFenced
	case int64(6):
		return nil, errors.New("sessionstore: usage window differs from deployment configuration")
	case int64(5):
		return nil, ErrWakeConflict
	case int64(3):
		return nil, ErrControlLimit
	}
	if reply[0] != int64(1) {
		return nil, errors.New("sessionstore: invalid control reply")
	}
	return reply, nil
}
func decodeControlLease(reply []interface{}) (ControlLease, error) {
	if len(reply) != 4 {
		return ControlLease{}, errors.New("sessionstore: invalid control lease reply")
	}
	holder, ok := reply[1].(string)
	if !ok {
		return ControlLease{}, errors.New("sessionstore: invalid control holder")
	}
	epoch, err := strconv.ParseUint(fmt.Sprint(reply[2]), 10, 64)
	if err != nil {
		return ControlLease{}, err
	}
	expiry, err := strconv.ParseInt(fmt.Sprint(reply[3]), 10, 64)
	return ControlLease{Holder: holder, Epoch: epoch, ExpiresAt: time.UnixMilli(expiry)}, err
}
func (r *Redis) ClaimControl(ctx context.Context, holder string, ttl time.Duration) (ControlLease, error) {
	if !validControl(holder, ttl) {
		return ControlLease{}, errors.New("sessionstore: invalid control lease")
	}
	reply, err := r.controlOperation(ctx, "claim", ControlLease{Holder: holder}, ttl)
	if err != nil {
		return ControlLease{}, err
	}
	return decodeControlLease(reply)
}
func (r *Redis) RenewControl(ctx context.Context, lease ControlLease, ttl time.Duration) (ControlLease, error) {
	if !validControl(lease.Holder, ttl) {
		return ControlLease{}, errors.New("sessionstore: invalid control lease")
	}
	reply, err := r.controlOperation(ctx, "renew", lease, ttl)
	if err != nil {
		return ControlLease{}, err
	}
	return decodeControlLease(reply)
}
func (r *Redis) ReleaseControl(ctx context.Context, lease ControlLease) error {
	_, err := r.controlOperation(ctx, "release", lease, 0)
	return err
}
func (r *Redis) ControlRecords(ctx context.Context, lease ControlLease) (map[string]json.RawMessage, error) {
	reply, err := r.controlOperation(ctx, "records", lease, 0)
	if err != nil {
		return nil, err
	}
	if len(reply) != 3 {
		return nil, errors.New("sessionstore: invalid control records")
	}
	return decodeControlRecords(reply[1:], MaxControlRecords+MaxCreateRecords, maxControlKeyBytes)
}
func (r *Redis) CleanupRecords(ctx context.Context, lease ControlLease) (map[string]json.RawMessage, error) {
	reply, err := r.controlOperation(ctx, "cleanups", lease, 0)
	if err != nil {
		return nil, err
	}
	if len(reply) != 2 {
		return nil, errors.New("sessionstore: invalid cleanup records")
	}
	return decodeControlRecords(reply[1:], MaxCleanupRecords, maxCleanupKeyBytes)
}

func decodeControlRecords(hashes []interface{}, limit, keyLimit int) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	for _, hash := range hashes {
		values, ok := hash.([]interface{})
		if !ok || len(values)%2 != 0 {
			return nil, errors.New("sessionstore: invalid control records")
		}
		for i := 0; i < len(values); i += 2 {
			key := fmt.Sprint(values[i])
			if strings.HasPrefix(key, "record:") {
				data := json.RawMessage(fmt.Sprint(values[i+1]))
				if !recordValid(strings.TrimPrefix(key, "record:"), data, keyLimit) {
					return nil, ErrControlLimit
				}
				out[strings.TrimPrefix(key, "record:")] = data
			}
		}
	}
	if len(out) > limit {
		return nil, ErrControlLimit
	}
	return out, nil
}
func (r *Redis) PutControlRecord(ctx context.Context, lease ControlLease, key string, data json.RawMessage) error {
	if !controlRecordValid(key, data) {
		return ErrControlLimit
	}
	limit := MaxControlRecords
	if strings.HasPrefix(key, "create:") {
		limit = MaxCreateRecords
	}
	change := membershipChange(ctx)
	_, err := r.controlOperation(ctx, "put", lease, 0, key, string(data), limit, change.reserve, liveField(change.admit), change.admit.Worker.String(), MaxLiveRecords, MaxCleanupRecords)
	return err
}
func (r *Redis) PutCleanupRecord(ctx context.Context, lease ControlLease, key string, data json.RawMessage) error {
	if !recordValid(key, data, maxCleanupKeyBytes) {
		return ErrControlLimit
	}
	d, _ := ctx.Value(retiredMembershipKey{}).(retiredMembership)
	_, err := r.controlOperation(ctx, "put_cleanup", lease, 0, key, string(data), MaxCleanupRecords, liveField(d.current), d.current.Worker.String(), liveField(d.previous), d.previous.Worker.String())
	return err
}
func (r *Redis) DeleteWorkerRegistration(ctx context.Context, lease ControlLease, name string) error {
	_, err := r.controlOperation(ctx, "retire_worker", lease, 0, name)
	return err
}

func (r *Redis) PutControlIntent(ctx context.Context, intent ControlIntent) error {
	intent.retainCreateReservation()
	data, err := intentBody(intent)
	if err != nil {
		return err
	}
	return r.writeControlIntent(ctx, "put", intent.ID, intent.Token, data)
}
func (r *Redis) writeControlIntent(ctx context.Context, op, id, token string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	result, err := controlIntentScript.Run(ctx, r.client, []string{r.intentKey(id)}, op, token, data).Int()
	if err != nil {
		return classify("control_intent_"+op, err)
	}
	if result != 1 {
		if op == "put" {
			return ErrLeaseHeld
		}
		return ErrLeaseLost
	}
	return nil
}
func (r *Redis) DeleteControlIntent(ctx context.Context, id, token string) error {
	return r.writeControlIntent(ctx, "delete", id, token, nil)
}
func (r *Redis) journalCandidate(ctx context.Context, candidate Lease) error {
	intent, ok := ctx.Value(transitionIntentKey{}).(transitionIntent)
	if !ok {
		return nil
	}
	if intent.ID != candidate.SessionID {
		return errors.New("sessionstore: transition intent ID mismatch")
	}
	data, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	return r.writeControlIntent(ctx, "candidate", intent.ID, intent.Token, data)
}
func (r *Redis) ControlIntents(ctx context.Context) ([]ControlIntent, error) {
	var mu sync.Mutex
	seen := map[string]bool{}
	out := []ControlIntent{}
	scan := func(ctx context.Context, node *redis.Client) error {
		var cursor uint64
		for {
			keys, next, err := node.Scan(ctx, cursor, escapeRoutePattern(r.prefix+"control-intent:")+"*", 100).Result()
			if err != nil {
				return err
			}
			for _, key := range keys {
				mu.Lock()
				duplicate := seen[key]
				seen[key] = true
				size := len(seen)
				mu.Unlock()
				if duplicate {
					continue
				}
				if size > MaxControlIntents {
					return ErrControlLimit
				}
				reply, err := controlIntentScript.Run(ctx, r.client, []string{key}, "get", "").Slice()
				if err != nil {
					return err
				}
				if len(reply) != 2 {
					return errors.New("sessionstore: invalid control intent read")
				}
				if reply[0] == nil {
					continue
				}
				body, ok := reply[0].(string)
				if !ok || len(body) > MaxControlRecordBytes {
					return ErrControlLimit
				}
				var intent ControlIntent
				if err := json.Unmarshal([]byte(body), &intent); err != nil {
					return err
				}
				if _, err := intentBody(intent); err != nil {
					return err
				}
				if key != r.intentKey(intent.ID) {
					return errors.New("sessionstore: control intent key mismatch")
				}
				if reply[1] != nil {
					if err := json.Unmarshal([]byte(fmt.Sprint(reply[1])), &intent.Candidate); err != nil {
						return err
					}
				}
				mu.Lock()
				out = append(out, intent)
				mu.Unlock()
			}
			cursor = next
			if cursor == 0 {
				return nil
			}
		}
	}
	var err error
	if cluster, ok := r.client.(*redis.ClusterClient); ok {
		err = cluster.ForEachMaster(ctx, scan)
	} else {
		err = scan(ctx, r.client.(*redis.Client))
	}
	if err != nil {
		return nil, classify("control_intents", err)
	}
	return out, nil
}

// SettleWorkerTransitions includes staged worker-index candidates, not merely
// committed ListByWorker results. This fences delayed creates after a restart.
func (r *Redis) SettleWorkerTransitions(ctx context.Context, worker OwnerID) error {
	members, err := r.client.ZRange(ctx, r.indexKey(worker), 0, -1).Result()
	if err != nil {
		return classify("control_worker_candidates", err)
	}
	if len(members) > MaxControlIntents {
		return ErrControlLimit
	}
	for _, member := range members {
		var item struct {
			ID    string
			Epoch uint64
		}
		if err := json.Unmarshal([]byte(member), &item); err != nil {
			return err
		}
		id, err := base64.RawURLEncoding.DecodeString(item.ID)
		if err != nil {
			return err
		}
		if _, _, err := r.Settle(ctx, Lease{SessionID: string(id), Worker: worker, Epoch: item.Epoch}); err != nil {
			return err
		}
	}
	return nil
}

func (r *Redis) CheckRouteAuthority(ctx context.Context, epoch uint64) error {
	_, err := r.controlOperation(ctx, "route_authority", ControlLease{Epoch: epoch}, 0)
	return err
}
