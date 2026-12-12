package localworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"

	"mlx-inference-mesh/internal/inference"
)

type Client struct {
	socket string
	active chan struct{}
}

func New(socket string) *Client {
	return &Client{socket: socket, active: make(chan struct{}, 1)}
}

// Generate holds the worker slot and delivers events in order until generation ends.
func (c *Client) Generate(ctx context.Context, request inference.Request, handle func(inference.Event) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	default:
		return inference.ErrBusy
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return fmt.Errorf("connect to MLX worker: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return fmt.Errorf("send generation request: %w", err)
	}

	events := bufio.NewScanner(conn)
	events.Buffer(make([]byte, 4096), 1<<20)
	for events.Scan() {
		var event inference.Event
		if err := json.Unmarshal(events.Bytes(), &event); err != nil {
			return fmt.Errorf("decode worker event: %w", err)
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
		if err := handle(event); err != nil {
			return err
		}
		if event.FinishReason != "" {
			return nil
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := events.Err(); err != nil {
		return fmt.Errorf("read worker stream: %w", err)
	}
	return errors.New("MLX worker disconnected before generation finished")
}
