package peerstage

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"ai-inference-mesh/internal/inference"
)

func TestPipelinePrefill(t *testing.T) {
	for _, mode := range []string{"overlap", "legacy", "failure", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			pipe := func() (net.Conn, net.Conn) {
				a, b := net.Pipe()
				t.Cleanup(func() { a.Close(); b.Close() })
				_ = a.SetDeadline(time.Now().Add(3 * time.Second))
				return a, b
			}
			first, in := pipe()
			last, out := pipe()
			w0, l0 := pipe()
			w1, l1 := pipe()
			log, err := os.CreateTemp(t.TempDir(), "inputs")
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			creds := Credentials{localStreams: &sync.Map{}}
			creds.localStreams.Store("tail", &localPeerListener{ctx: ctx, handle: func(_ context.Context, stream peerStream) {
				if _, _, err := expectFrame(stream, attachActivation); err != nil {
					return
				}
				if writeFrame(stream, frame{Kind: activationAttached, PrefillDeflate: mode != "legacy"}, nil) != nil {
					return
				}
				tail := stageServer{info: stageInfo{Hidden: 32, Rank: 1, Stages: 2}}
				tail.drive(&stageSession{ctx: ctx, local: l1, control: out, inputLog: log}, stream.(stageStream), false)
			}})
			observed := make(chan int, 3)
			lifetime := WithPrefillObserver(ctx, func(layers, tokens int, compute, handoff time.Duration) {
				if layers != 4 || compute <= 0 || handoff <= 0 {
					observed <- 0
					return
				}
				observed <- tokens
			})
			head := stageServer{credentials: creds, lifetime: lifetime, info: stageInfo{Stages: 2, End: 4}}
			go func() {
				defer in.Close()
				head.drive(&stageSession{ctx: ctx, local: l0, next: "tail"}, in, true)
			}()
			stage := stageInfo{ContextLimit: 8192}
			p := route{links: []*link{{stream: first, pipelined: true}, {stream: last, pipelined: mode != "legacy"}}, stages: []stageInfo{stage, stage}}
			type outcome struct {
				result frame
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				_, result, err := p.prefill(inference.Request{MaxTokens: 1})
				done <- outcome{result, err}
			}()
			send := func(c net.Conn, f frame, data []byte) {
				t.Helper()
				if err := writeFrame(c, f, data); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := expectFrame(w0, "tokenize"); err != nil {
				t.Fatal(err)
			}
			tokens := make([]int, maxChunk+3)
			tokens[0], tokens[maxChunk], tokens[maxChunk+2] = 1, 2, 3
			send(w0, frame{Kind: "tokens", Tokens: tokens}, nil)
			counts := []int{maxChunk, 2, 1}
			compute := func(i int) {
				t.Helper()
				f, _, err := expectFrame(w0, "forward")
				if err != nil || f.Count != counts[i] || f.Tokens[0] != i+1 || f.Sample != (i == 2) || f.Pipelined {
					t.Fatalf("head chunk %d: count %d, error %v", i, f.Count, err)
				}
				data := make([]byte, 4*32*f.Count)
				data[2] = byte(i + 1)
				send(w0, frame{Kind: "activation", Count: f.Count, Sample: f.Sample}, data)
			}
			compute(0)
			for i, count := range counts {
				f, data, err := expectFrame(w1, "forward")
				if err != nil || f.Count != count || len(data) != 4*32*count || data[2] != byte(i+1) || !f.Prefill || f.Sample != (i == 2) || f.Pipelined || f.PrefillDeflate || f.Packed {
					t.Fatalf("tail chunk %d: %+v, error %v", i, f, err)
				}
				// Withhold the tail's result until the head finishes its next chunk.
				if i < 2 && mode != "legacy" {
					compute(i + 1)
				}
				if mode == "failure" || mode == "cancel" {
					if mode == "cancel" {
						cancel()
					} else {
						w1.Close()
					}
					select {
					case got := <-done:
						if got.err == nil {
							t.Fatal("lost chunk accepted")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("prefill stalled")
					}
					return
				}
				send(w1, frame{Kind: "result", Token: 40 + i}, nil)
				if i < 2 && mode == "legacy" {
					compute(i + 1)
				}
			}
			select {
			case got := <-done:
				if got.err != nil || got.result.Token != 42 {
					t.Fatalf("got %+v", got)
				}
				if mode == "overlap" && (len(observed) != 1 || <-observed != maxChunk) {
					t.Fatal("expected one full pipeline timing sample")
				}
				if mode == "legacy" && len(observed) != 0 {
					t.Fatal("timed legacy handoff")
				}
				if _, err := log.Seek(0, 0); err != nil {
					t.Fatal(err)
				}
				for i, count := range counts {
					f, data, err := expectFrame(log, "input")
					if err != nil || f.Count != count || len(data) == 0 || data[0] != byte(i+1) {
						t.Fatalf("checkpoint chunk %d: %+v, error %v", i, f, err)
					}
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
