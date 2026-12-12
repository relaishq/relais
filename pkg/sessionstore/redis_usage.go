package sessionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/relaishq/relais/pkg/storage"
)

func (r *Redis) usageKey() string { return r.controlKey() + ":usage" }

// Prepare all reads and permission checks before either journal changes.
// The returned closure contains only prevalidated hash writes. No report is
// computed under the lifecycle fence.
const usageWriterLua = `
local function usage_change(key, from, to, at, configuredWidth, offset)
 if not key then return function() end end
 local function member(field) return 'm:'..redis.sha1hex(field) end
 local inc
 if from then inc=redis.call('HGET',key,member(from)) else inc=redis.sha1hex(to) end
 if not redis.acl_check_cmd('HSET',key,'seq','0') or
  (from and not redis.acl_check_cmd('HDEL',key,member(from))) then
  error('NOPERM usage journal')
 end
 if from and to then
  return function()
   if inc then redis.call('HSET',key,member(to),inc) else redis.call('HSET',key,'uncertain',1) end
   redis.call('HDEL',key,member(from))
  end
 end
 local meta=redis.call('HMGET',key,'seq','last','width','active','reversed_until')
 local seq=(tonumber(meta[1]) or 0)+1+(offset or 0)
 local active=(tonumber(meta[4]) or 0)+(to and 1 or -1)-(offset or 0)
 local prev=(offset and offset>0) and at or tonumber(meta[2]) or at
 local width=tonumber(configuredWidth) or tonumber(meta[3])
 if not width or width<=0 then return function() redis.call('HSET',key,'uncertain',1) end end
 local uncertain=not inc or not meta[1] or not meta[2] or not meta[4] or tonumber(meta[3])~=width
 local reversedUntil=prev>at and math.max(prev,tonumber(meta[5]) or 0)
 inc=inc or redis.sha1hex(from)
 local event=(to and 'admit/' or 'terminal/')..inc
 local fact=cjson.encode({seq=seq,at=at,prev=prev,window=at-at%width,event=event,inc=inc})
 return function()
  redis.call('HSET',key,'seq',seq,'last',at,'active',active,'width',width,'f:'..(seq%4096),fact)
  if reversedUntil then redis.call('HSET',key,'reversed_until',reversedUntil) end
  if uncertain then redis.call('HSET',key,'uncertain',1) end
  if to then redis.call('HSET',key,member(to),inc) else redis.call('HDEL',key,member(from)) end
 end
end
`

const usageReadLua = `
local t=redis.call('TIME')
return {tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000),redis.call('HGETALL',KEYS[1])}
`

// ReadUsagePeak opens a keyless primary connection for this one query. It
// requires a named ACL credential. durable declares the selected store's
// acknowledged-write guarantee since the deployment's usage origin.
func ReadUsagePeak(ctx context.Context, cfg storage.RedisConfig, durable bool) (UsageReport, error) {
	if cfg.Username == "" || cfg.Password == "" {
		return UsageReport{}, errors.New("sessionstore: usage query requires a named Redis credential")
	}
	r, err := newKeylessRedis(ctx, cfg, "usage")
	if err != nil {
		return UsageReport{}, err
	}
	defer func() { _ = r.Close() }()
	return r.UsagePeak(ctx, durable)
}

func (r *Redis) UsagePeak(ctx context.Context, durable bool) (UsageReport, error) {
	u, now, err := r.usageSnapshot(ctx)
	if err != nil {
		return UsageReport{}, err
	}
	return u.report(now, durable), nil
}

func (r *Redis) usageSnapshot(ctx context.Context) (usageEvidence, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	rows, err := r.client.EvalRO(ctx, usageReadLua, []string{r.usageKey()}).Slice()
	if err != nil {
		return usageEvidence{}, 0, err
	}
	if len(rows) != 2 {
		return usageEvidence{}, 0, errors.New("sessionstore: invalid usage reply")
	}
	now, ok := rows[0].(int64)
	entries, valid := rows[1].([]any)
	if !ok || !valid || len(entries)%2 != 0 {
		return usageEvidence{}, 0, errors.New("sessionstore: invalid usage evidence")
	}
	u := usageEvidence{facts: make(map[int64]UsageFact)}
	meta := make(map[string]string)
	for i := 0; i < len(entries); i += 2 {
		key := fmt.Sprint(entries[i])
		value := fmt.Sprint(entries[i+1])
		if strings.HasPrefix(key, "f:") {
			var f UsageFact
			if json.Unmarshal([]byte(value), &f) == nil && key == fmt.Sprintf("f:%d", f.Sequence%usageCapacity) {
				u.facts[f.Sequence] = f
			}
		} else if strings.HasPrefix(key, "m:") {
			u.active++
		} else {
			meta[key] = value
		}
	}
	for key, target := range map[string]*int64{"origin": &u.origin, "width": &u.width, "seq": &u.head, "last": &u.last} {
		n, err := strconv.ParseInt(meta[key], 10, 64)
		if err != nil {
			u.uncertain = true
			u.unknownDeliveryBoundary = true
		}
		*target = n
	}
	if high, present := meta["reversed_until"]; present {
		var err error
		u.reversedUntil, err = strconv.ParseInt(high, 10, 64)
		if err != nil || u.reversedUntil <= 0 {
			u.uncertain = true
		}
	}
	projected, err := strconv.Atoi(meta["active"])
	u.activeUnverified = err != nil || projected != u.active
	u.uncertain = u.uncertain || meta["uncertain"] != ""
	if raw, ok := meta[usageReceiptField]; ok {
		u.unknownDeliveryBoundary = u.unknownDeliveryBoundary || !u.decodeReceipt(raw)
	}
	return u, now, nil
}

func (d *deliveryReceipt) decodeReceipt(raw string) bool {
	return json.Unmarshal([]byte(raw), d) == nil && d.Acknowledged > 0
}

func (r *Redis) PendingUsage(ctx context.Context, durable bool) ([]UsageBatch, error) {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	fields, err := r.client.HMGet(ctx, r.usageKey(), "seq", usageReceiptField).Result()
	if err != nil {
		return nil, err
	}
	var receipt deliveryReceipt // No receipt means nothing has been acknowledged yet.
	if raw, ok := fields[1].(string); ok && !receipt.decodeReceipt(raw) {
		return nil, errors.New("sessionstore: unknown usage delivery boundary")
	}
	if receipt.Acknowledged < 1<<53 && fields[0] == strconv.FormatInt(receipt.Acknowledged, 10) {
		return nil, nil
	}
	// New facts or acknowledgements can arrive after HMGET. Build the pass
	// from the snapshot's own head and receipt.
	u, now, err := r.usageSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return u.batches(now, durable)
}

const usageAckLua = `
local m=redis.call('HMGET',KEYS[1],'origin','seq',ARGV[1])
if m[1]~=ARGV[2] then return 0 end
local cursor=m[3] and cjson.decode(m[3]).acknowledged or 0
local next=cjson.decode(ARGV[4]).acknowledged
if cursor~=tonumber(ARGV[3]) or next<=cursor or next>tonumber(m[2]) then return 0 end
redis.call('HSET',KEYS[1],ARGV[1],ARGV[4])
return 1
`

func (r *Redis) AcknowledgeUsage(ctx context.Context, b UsageBatch) error {
	ctx, cancel := context.WithTimeout(ctx, transitionCommandLimit)
	defer cancel()
	raw, err := json.Marshal(b.receipt)
	if err != nil {
		return err
	}
	n, err := r.client.Eval(ctx, usageAckLua, []string{r.usageKey()}, usageReceiptField, b.Origin.UnixMilli(), b.After, raw).Int()
	if err == nil && n != 1 {
		return errUsageCursor
	}
	return err
}
