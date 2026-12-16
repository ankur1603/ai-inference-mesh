// Package llamabackend adapts a locally managed llama-server process to Mesh text generation.
package llamabackend

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"ai-inference-mesh/internal/inference"
)

type Server struct {
	url, alias, key string
	client          *http.Client
	cancel          context.CancelFunc
	done            chan struct{}
	err             error
}

func Start(ctx context.Context, binary, model, alias string, contextTokens, gpuLayers, threads int) (*Server, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	ctx, cancel := context.WithCancel(ctx)
	server := &Server{url: "http://" + address, alias: alias, key: rand.Text(), cancel: cancel,
		done: make(chan struct{}), client: &http.Client{Transport: &http.Transport{}}}
	cmd := exec.CommandContext(ctx, binary, "--model", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--api-key", server.key, "--alias", alias, "--parallel", "1", "--ctx-size", strconv.Itoa(contextTokens),
		"--gpu-layers", strconv.Itoa(gpuLayers), "--threads", strconv.Itoa(threads))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	go func() { server.err = cmd.Wait(); close(server.done) }()
	startup, stop := context.WithTimeout(ctx, 3*time.Minute)
	defer stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-server.done:
			server.Close()
			return nil, fmt.Errorf("llama-server exited before becoming ready: %v", server.err)
		case <-startup.Done():
			server.Close()
			return nil, fmt.Errorf("llama-server readiness: %w", startup.Err())
		case <-tick.C:
			probe, done := context.WithTimeout(startup, time.Second)
			res, err := server.request(probe, http.MethodGet, "/v1/models", nil)
			if err == nil {
				res.Body.Close()
			}
			done()
			if err == nil && res.StatusCode == http.StatusOK {
				return server, nil
			}
		}
	}
}

func (s *Server) Done() <-chan struct{} { return s.done }
func (s *Server) Err() error            { <-s.done; return s.err }
func (s *Server) Close()                { s.cancel(); <-s.done; s.client.CloseIdleConnections() }

func (s *Server) request(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	return s.client.Do(req)
}

func (s *Server) Generate(ctx context.Context, request inference.Request, emit func(inference.Event) error) error {
	body, err := json.Marshal(struct {
		inference.Request
		Model    string          `json:"model"`
		Stream   bool            `json:"stream"`
		Options  map[string]bool `json:"stream_options"`
		Template map[string]bool `json:"chat_template_kwargs"`
	}{request, s.alias, true, map[string]bool{"include_usage": true}, map[string]bool{"enable_thinking": false}})
	if err != nil {
		return err
	}
	res, err := s.request(ctx, http.MethodPost, "/v1/chat/completions", body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("llama-server returned HTTP %d", res.StatusCode)
	}
	return readCompletion(res, emit)
}

func readCompletion(res *http.Response, emit func(inference.Event) error) error {
	lines := bufio.NewScanner(res.Body)
	lines.Buffer(make([]byte, 4096), 1<<20)
	var final inference.Event
	for lines.Scan() {
		line, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			if final.FinishReason == "" {
				return errors.New("llama-server ended without a finish reason")
			}
			return emit(final)
		}
		var event struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return err
		}
		if event.Usage != nil {
			final.PromptTokens, final.CompletionTokens = event.Usage.Prompt, event.Usage.Completion
		}
		if len(event.Choices) == 0 {
			continue
		}
		choice := event.Choices[0]
		if choice.FinishReason != "" {
			final.FinishReason = choice.FinishReason
		}
		if choice.Delta.Content != "" {
			if err := emit(inference.Event{Text: choice.Delta.Content}); err != nil {
				return err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return errors.New("llama-server disconnected before completion")
}
