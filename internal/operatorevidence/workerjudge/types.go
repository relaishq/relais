// Package workerjudge replays worker replacement observations without contacting
// a caller, a control plane or a machine group. Times are nanoseconds since the
// start of the bound caller generation unless the field names another clock.
package workerjudge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/relaishq/relais/pkg/callharness"
)

const Version = 1

type Input struct {
	Version int    `json:"version"`
	Run     string `json:"run"`
	Builds  Builds `json:"builds"`
	A       Case   `json:"a"`
	B       Case   `json:"b"`
}

// Each value identifies the actual bytes used. Server identifies the manifest
// covering the archives in use. No address or raw process ID enters the result.
type Builds struct {
	Operator string `json:"operator"`
	Server   string `json:"server"`
	Caller   string `json:"caller"`
	Judge    string `json:"judge"`
	Template string `json:"template"`
	Boot     string `json:"boot"`
}

func (b Builds) Digest() string {
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type Binding struct {
	Run        string `json:"run"`
	Case       string `json:"case"`
	Step       string `json:"step"`
	Builds     string `json:"builds"`
	Generation string `json:"generation"`
}

type Case struct {
	Binding   Binding    `json:"binding"` // plan
	Expected  []CallID   `json:"expected"`
	Procedure string     `json:"procedure"`
	Cleanup   string     `json:"cleanup"`
	Cost      string     `json:"costRecord"`
	Before    Snapshot   `json:"before"`
	Actions   []Action   `json:"actions"` // ordered mutation replies, including unknown effects
	After     Snapshot   `json:"after"`
	Admission Admission  `json:"admission"`
	Retired   Retirement `json:"retired"`
	Created   Placement  `json:"created"` // new call in case A
	Handoff   Handoff    `json:"handoff"`
	Generator Generator  `json:"generator"`
	Calls     []Call     `json:"calls"`
	Close     Close      `json:"close"`
}

type Worker struct {
	Instance     string `json:"instance"`
	Address      string `json:"address"` // primary private address alias
	Process      string `json:"process"`
	Registration string `json:"registration"`
}

type Relay struct {
	Slot  string `json:"slot"`
	Epoch uint64 `json:"epoch"`
}

type Member struct {
	Worker  Worker  `json:"worker"`
	Zone    string  `json:"zone"`
	Healthy bool    `json:"healthy"`           // machine is healthy in the group
	Serving bool    `json:"serving"`           // application healthy and accepting placements
	Unready []Relay `json:"unready,omitempty"` // observed ineligible pairs
	Ready   []Relay `json:"ready"`             // eligible relay/worker pairs at these relay epochs
}

type Owner struct {
	Session      string `json:"session"`
	Process      string `json:"process"`
	Registration string `json:"registration"`
	Epoch        uint64 `json:"epoch"`
}

type Snapshot struct {
	Binding Binding  `json:"binding"`
	Group   string   `json:"group"`
	Control string   `json:"control"` // running control process
	Size    []int    `json:"size"`    // minimum, desired, maximum
	Zones   []string `json:"zones"`   // allowed placements
	Relays  []Relay  `json:"relays"`
	Members []Member `json:"members"`
	Owners  []Owner  `json:"owners"` // live leases from the same private control observation
	Cursor  uint64   `json:"cursor"`
	Settled bool     `json:"settled"`
}

type Action struct {
	Binding         Binding    `json:"binding"`
	ID              string     `json:"id"`
	Group           string     `json:"group"`
	Kind            string     `json:"kind"`   // terminate-owner or restore-zone
	Target          string     `json:"target"` // instance for A, returning zone for B
	Effect          string     `json:"effect"` // applied, refused, unknown
	WithoutShutdown bool       `json:"withoutShutdown"`
	Activities      []Activity `json:"activities"` // complete sequence since the settled cursor
	Complete        bool       `json:"complete"`
}

type Activity struct {
	Cursor        uint64 `json:"cursor"`
	Action        string `json:"action"`
	Kind          string `json:"kind"`  // launch or retire
	Cause         string `json:"cause"` // owner-loss or zone-balance
	Instance      string `json:"instance"`
	Zone          string `json:"zone"`
	Completed     bool   `json:"completed"`
	HealthyBefore bool   `json:"healthyBefore"`
	ServingBefore bool   `json:"servingBefore"`
}

// Admission is a projection of the first registration decision on control.
// The heartbeat and challenge results come from their respective verifiers.
// A denied credential is a deployment failure only for the identified member.
type Admission struct {
	Binding           Binding `json:"binding"`
	Control           string  `json:"control"`
	Worker            Worker  `json:"worker"`
	Source            string  `json:"source"`
	Decision          string  `json:"decision"`
	Heartbeat         string  `json:"heartbeat"`
	Challenge         string  `json:"challenge"`     // fresh verified inventory response
	SentChallenge     string  `json:"sentChallenge"` // digests of the issued and authenticated response nonce
	AnsweredChallenge string  `json:"answeredChallenge"`
	InventoryProcess  string  `json:"inventoryProcess"`
	InventoryAddress  string  `json:"inventoryAddress"`
	Inventory         *int    `json:"inventory"`
	Sessions          *int    `json:"sessions"`
}

// Retirement times share the caller generation's monotonic origin. Polls bound
// disappearance. LastContact bounds the control plane's own last-contact record
// mapped onto that origin. The judge reads two minutes on the caller clock as the
// control's grace, so the interval must also absorb any rate difference between
// the two clocks over the grace.
type Retirement struct {
	Binding     Binding       `json:"binding"`
	Control     string        `json:"control"`
	Worker      Worker        `json:"worker"`
	Recovered   bool          `json:"recovered"`
	Leases      *int          `json:"leases"`
	LastContact Bounds        `json:"lastContact"`
	LastPresent time.Duration `json:"lastPresentNs"`
	FirstAbsent time.Duration `json:"firstAbsentNs"`
}

type Bounds = callharness.DurationInterval

type Handoff struct {
	Binding       Binding `json:"binding"`
	Action        string  `json:"action"`
	Control       string  `json:"control"`
	From          Owner   `json:"from"`
	To            Owner   `json:"to"`
	Path          string  `json:"path"`
	Result        string  `json:"result"`           // completed or lost
	Request       *Bounds `json:"request"`          // caller markers around submission
	Completion    *Bounds `json:"completion"`       // bounded control recovery on caller clock
	Origin        string  `json:"origin,omitempty"` // control-move or worker-kill
	OriginProcess string  `json:"originProcess,omitempty"`
	ActualStart   *Bounds `json:"actualStart,omitempty"` // mapped control move start or measured worker kill
}

// Placement records control's initial lease for the newly dialed call.
type Placement struct {
	Binding Binding `json:"binding"`
	Control string  `json:"control"`
	Call    CallID  `json:"call"`
	Owner   Owner   `json:"owner"`
}

type Close struct {
	Binding    Binding  `json:"binding"`
	Control    string   `json:"control"`
	Released   []string `json:"released"`
	Idle       bool     `json:"idle"`
	Unassisted bool     `json:"unassisted"`
}

type CallID struct {
	Ordinal int    `json:"ordinal"` // starts at one; third A call is the new placement
	Session string `json:"session"`
	Peer    string `json:"peer"`
}

type Call struct {
	Binding       Binding       `json:"binding"`
	ID            CallID        `json:"id"`
	FinalPeer     string        `json:"finalPeer"`
	Started       time.Duration `json:"startedNs"`
	Hangup        time.Duration `json:"hangupNs"`
	HungUp        bool          `json:"hungUp"`
	PlannedHangup bool          `json:"plannedHangup,omitempty"` // caller reached its scheduled hangup
	Placement     string        `json:"placement"`               // ordinary or pinned
	Transport     *Transport    `json:"transport"`
	Consent       *Consent      `json:"consent"`
	Audio         *Track        `json:"audio"`
	Video         *Track        `json:"video"`
}

type Transport struct {
	Complete        bool `json:"complete"`
	Reconnects      *int `json:"reconnects"`
	Renegotiations  *int `json:"renegotiations"`
	Restarts        *int `json:"iceRestarts"`
	IntegrityErrors *int `json:"integrityErrors"`
}

// Unanswered brackets, in start order, the writes of requests still without
// an answer at hangup; the caller lists at most MaxUnanswered. Incomplete
// means the caller's list may miss or misattribute a request.
type Consent struct {
	First      time.Duration `json:"firstAnswerNs"`
	Last       time.Duration `json:"lastAnswerNs"`
	Requests   int           `json:"requests"`
	Answers    int           `json:"answers"`
	Unanswered []ConsentSend `json:"unanswered,omitempty"`
	Incomplete bool          `json:"unansweredIncomplete,omitempty"`
}

// MaxUnanswered bounds Consent.Unanswered. A takeover leaves about one.
const MaxUnanswered = 16

// ConsentSend brackets one request's UDP write.
type ConsentSend struct {
	Start time.Duration `json:"startNs"`
	End   time.Duration `json:"endNs"`
}

// Live contains identified sends with qualifying returns. For video, only
// decoded, non-repeated frames qualify. Arrivals contains decrypted packets
// from the track from first media through hangup, including event boundaries.
type Track struct {
	Complete  bool                         `json:"complete"`
	Arrivals  []time.Duration              `json:"arrivalsNs"`
	Live      []Return                     `json:"live"`
	LastWrite time.Duration                `json:"lastWriteNs"` // latest successful caller send
	Written   int                          `json:"written"`
	Delivery  *callharness.ContentDelivery `json:"delivery"`
}

type Return struct {
	Sent     time.Duration `json:"sentNs"`
	Received time.Duration `json:"receivedNs"`
}

type Generator struct {
	Binding Binding  `json:"binding"`
	Samples []Sample `json:"samples"`
}

// Samples use the same generation-relative origin as the call markers.
type Sample struct {
	At       time.Duration  `json:"atNs"`
	Interval time.Duration  `json:"intervalNs"`
	CPU      *float64       `json:"cpuPerCore"`
	P99      *time.Duration `json:"p99Ns"`
	Max      *time.Duration `json:"maxNs"`
	Sent     uint64         `json:"sent"`
	Skipped  *uint64        `json:"skipped"`
}
