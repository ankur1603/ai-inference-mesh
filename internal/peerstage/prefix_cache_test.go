package peerstage

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"ai-inference-mesh/internal/artifact"
	"ai-inference-mesh/internal/inference"
)

func TestPromptPrefixAcrossStageSessions(t *testing.T) {
	t.Run("large stage fits disk budget", func(t *testing.T) {
		testPromptPrefixAcrossStageSessions(t, 512<<20, prefixStride*2)
	})
	t.Run("large stage exceeds disk budget", func(t *testing.T) {
		testPromptPrefixAcrossStageSessions(t, 144<<20, 0)
	})
}

const largePrefixFixtureBytes = 146 << 20

func testPromptPrefixAcrossStageSessions(t *testing.T, limit int64, extendedHit int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	creds := testQUICCredentials(t)
	defer creds.Close()
	dir, err := os.MkdirTemp("", "mesh-prefix-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	root := filepath.Join(dir, "cache")
	checkpoints, err := artifact.OpenStageScratch(ctx, root, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoints.Close()
	var addresses []string
	var stages []<-chan error
	for rank := range 2 {
		socket := filepath.Join(dir, fmt.Sprintf("%d.sock", rank))
		info := stageInfo{Bundle: "bundle", Config: "config", Rank: rank, Stages: 2, Layers: 2,
			Start: rank, End: rank + 1, Hidden: 1, ContextLimit: 8192, PrefixCache: true, PrefixSizing: rank == 0}
		startPrefixTestWorker(t, socket, info)
		bound := make(chan string, 1)
		finished := make(chan error, 1)
		stages = append(stages, finished)
		go func() {
			scratch, err := artifact.OpenStageScratch(ctx, root, limit)
			if err != nil {
				finished <- err
				return
			}
			admission := ContextAdmission{
				Reserve:     func(context.Context, int) (io.Closer, error) { return io.NopCloser(strings.NewReader("")), nil },
				Retain:      func(lease io.Closer) { _ = lease.Close() },
				ManagedDisk: true,
				Scratch:     scratch,
			}
			err = Serve(ctx, "127.0.0.1:0", socket, "fixture", 1, creds, PeerIdentity{}, nil, admission, nil,
				func(reg Registration) error { bound <- reg.Address; return nil })
			scratch.Close()
			finished <- err
		}()
		select {
		case address := <-bound:
			addresses = append(addresses, address)
		case err := <-finished:
			t.Fatalf("stage %d: %v", rank, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	router, err := NewRouter("fixture", addresses, creds, checkpoints.Dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	router.WithCheckpointScratch(checkpoints)
	for _, tc := range []struct {
		name string
		hit  int
		size int
	}{
		{"initial", 0, prefixStride*2 + 6},
		{"extended", extendedHit, prefixStride*3 + 6},
		{"changed", 0, prefixStride*3 + 6},
	} {
		var tokens []inference.Event
		err := router.Generate(ctx, inference.Request{Messages: []inference.Message{{Role: "user", Content: tc.name}},
			MaxTokens: 2, TopP: 1}, func(event inference.Event) error {
			tokens = append(tokens, event)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(tokens) != 2 || tokens[0].Text != strconv.Itoa(tc.size) ||
			tokens[1].CachedPromptTokens != tc.hit || tokens[1].PromptTokens != tc.size {
			t.Fatalf("%s: %+v", tc.name, tokens)
		}
	}
	used, temporary, orphaned, err := artifact.StageCacheDisk(root)
	if err != nil || used > limit || temporary == 0 || orphaned != 0 {
		t.Fatalf("cache disk: %d used, %d temporary, %d orphaned, error %v", used, temporary, orphaned, err)
	}
	cancel()
	for _, stage := range stages {
		if err := <-stage; err != nil {
			t.Fatal(err)
		}
	}
	checkpoints.Close()
	used, temporary, orphaned, err = artifact.StageCacheDisk(root)
	if err != nil || used != 0 || temporary != 0 || orphaned != 0 {
		t.Fatalf("cache scratch survived shutdown: %d used, %d temporary, %d orphaned, error %v", used, temporary, orphaned, err)
	}
}

func startPrefixTestWorker(t *testing.T, socket string, info stageInfo) {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				position, emitted := 0, 0
				for {
					in, _, err := readFrame(conn)
					if err != nil {
						return
					}
					reply := frame{}
					var payload []byte
					switch in.Kind {
					case "info":
						reply = frame{Kind: "info", Stage: &info, SessionLimit: 1}
					case "begin":
						reply.Kind = "ready"
					case "end":
						_ = writeFrame(conn, frame{Kind: "ended"}, nil)
						return
					case "tokenize":
						size := prefixStride*3 + 6
						if in.Messages[0].Content == "initial" {
							size -= prefixStride
						}
						reply = frame{Kind: "tokens", Tokens: make([]int, size)}
						if in.Messages[0].Content == "changed" {
							reply.Tokens[0] = 1
						}
					case "forward":
						position += in.Count
						if info.Rank == 0 {
							reply = frame{Kind: "activation", Count: in.Count, Sample: in.Sample, Prefill: in.Prefill}
							payload = make([]byte, in.Count*4)
						} else {
							reply.Kind = "result"
							if in.Sample {
								emitted++
								reply.Event = &inference.Event{Text: strconv.Itoa(position), CompletionTokens: emitted}
								if emitted == 2 {
									reply.Event.FinishReason = "stop"
								}
							}
						}
					case "prefix_size":
						reply = frame{Kind: "prefix_size", ArtifactBytes: largePrefixFixtureBytes}
					case "prefix_save":
						if info.PrefixSizing && in.ArtifactBytes != largePrefixFixtureBytes {
							reply.Kind = "prefix_miss"
							break
						}
						if err := os.WriteFile(in.Text, fmt.Appendf(nil, "%04d", position), 0600); err != nil {
							return
						}
						if info.PrefixSizing && os.Truncate(in.Text, largePrefixFixtureBytes) != nil {
							return
						}
						reply.Kind = "prefix_ready"
					case "prefix_load":
						file, err := os.Open(in.Text)
						if err != nil {
							return
						}
						var state [4]byte
						_, err = io.ReadFull(file, state[:])
						_ = file.Close()
						if err != nil {
							return
						}
						position, err = strconv.Atoi(string(state[:]))
						if err != nil || position != in.Position {
							return
						}
						reply.Kind = "prefix_ready"
					}
					if writeFrame(conn, reply, payload) != nil {
						return
					}
				}
			}()
		}
	}()
}
