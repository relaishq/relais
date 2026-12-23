//go:build modellive

package gptlive

// Live-check hooks (pkg/callharness model live check). Built only with the
// modellive tag: no worker, test or CI build contains them.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"
)

// CreateReply is what the live check records of one create reply: the HTTP
// status, the time to the reply headers and, for a status other than 201,
// the vendor's error fields. Never a header, the request or an SDP.
type CreateReply struct {
	Status  int
	Elapsed time.Duration
	Type    string
	Code    string
	Param   string
	Message string // vendor text, with key-like tokens masked, at most 500 bytes
}

// CaptureCreateReplies reports every create reply to f, with the context
// of the Open that sent it, and copies vendor error codes into failures
// unmapped, so a contract mismatch can be read from the live check's
// report. Call it before the first Open.
func (a *Adapter) CaptureCreateReplies(f func(context.Context, CreateReply)) {
	a.client.Transport = captureTransport{next: a.client.Transport, report: f}
	a.variant.copyVendorCode = true
}

type captureTransport struct {
	next   http.RoundTripper // the pinned transport: the origin check runs first
	report func(context.Context, CreateReply)
}

var keyLike = regexp.MustCompile(`sk-[A-Za-z0-9_*.\-]+`)

func (t captureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	reply := CreateReply{Status: resp.StatusCode, Elapsed: time.Since(start)}
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorReply))
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var e struct {
			Error struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Param   any    `json:"param"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil {
			reply.Type, reply.Code, reply.Param = e.Error.Type, text(e.Error.Code), text(e.Error.Param)
			reply.Message = keyLike.ReplaceAllString(e.Error.Message, "sk-[masked]")
			if len(reply.Message) > 500 {
				reply.Message = reply.Message[:500]
			}
		}
	}
	t.report(r.Context(), reply)
	return resp, nil
}

func text(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
