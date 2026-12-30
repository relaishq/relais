// voice-worker is the voice agent of examples/voice-agent with a model server of
// the test instead of OpenAI.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"

	"github.com/relaishq/relais/examples/voice-agent/voice"
	"github.com/relaishq/relais/pkg/workerapp"
)

type provider struct{ url, key string }

func (p provider) Available() bool { return p.key != "" }

func (p provider) request(ctx context.Context, path string, value any) ([]byte, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+p.key)
	r.Header.Set("Worker-Process", strconv.Itoa(os.Getpid()))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model server status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (p provider) Transcribe(ctx context.Context, _ string, ogg []byte) (string, error) {
	text, err := p.request(ctx, "/transcribe", ogg)
	return string(text), err
}

func (p provider) Reply(ctx context.Context, _, text string, history []voice.Exchange) (string, error) {
	reply, err := p.request(ctx, "/reply", map[string]any{"text": text, "history": history})
	return string(reply), err
}

func (p provider) Speech(ctx context.Context, _, text string) (io.ReadCloser, error) {
	ogg, err := p.request(ctx, "/speech", text)
	return io.NopCloser(bytes.NewReader(ogg)), err
}

func main() {
	agent := voice.Registration(provider{os.Getenv("TEST_MODEL_URL"), os.Getenv("OPENAI_API_KEY")}, workerapp.SplitCheckpoints(os.Args[1:]))
	workerapp.Main(workerapp.Options{DefaultAgent: voice.Name, Agents: []workerapp.Registration{agent}})
}
