package localworker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"mlx-inference-mesh/internal/checkpoint"
	"mlx-inference-mesh/internal/inference"
)

type Client struct {
	socket         string
	active         chan struct{}
	process        *Process
	checkpointRoot string
	checkpointTTL  time.Duration
	nextCheckpoint int
}

func New(socket string, process *Process, checkpointRoot string, checkpointTTL time.Duration) *Client {
	return &Client{
		socket: socket, active: make(chan struct{}, 1), process: process, checkpointRoot: checkpointRoot, checkpointTTL: checkpointTTL,
	}
}

type workerRequest struct {
	inference.Request
	CheckpointID int   `json:"checkpoint_id,omitempty"`
	Restore      bool  `json:"restore,omitempty"`
	ReplayTokens []int `json:"replay_tokens,omitempty"`
}

type workerEvent struct {
	inference.Event
	CheckpointReady bool `json:"checkpoint_ready"`
}

var errWorkerConnection = errors.New("MLX worker connection lost")

// Generate holds the worker slot until generation or its one recovery attempt ends.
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
	if err := c.process.Ensure(ctx); err != nil {
		return err
	}

	wire := workerRequest{Request: request}
	var lease *checkpoint.Lease
	if c.checkpointRoot != "" {
		c.nextCheckpoint++
		dir := filepath.Join(c.checkpointRoot, strconv.Itoa(c.nextCheckpoint))
		if err := os.Mkdir(dir, 0700); err != nil {
			log.Printf("could not create KV checkpoint directory: %v", err)
		} else {
			wire.CheckpointID = c.nextCheckpoint
			lease = checkpoint.NewLease(dir, c.checkpointTTL)
			defer lease.Close()
		}
	}
	ready := false
	var delivered []int
	emit := func(event workerEvent) error {
		if event.CheckpointReady {
			ready = lease != nil && lease.Touch()
			return nil
		}
		if wire.CheckpointID != 0 && event.TokenID == nil {
			return errors.New("staged worker omitted a generated token ID")
		}
		if err := handle(event.Event); err != nil {
			return err
		}
		if ready {
			ready = lease.Touch()
		}
		if event.TokenID != nil && ready {
			delivered = append(delivered, *event.TokenID)
		}
		return nil
	}
	err := c.stream(ctx, wire, emit)
	if !ready || !errors.Is(err, errWorkerConnection) || ctx.Err() != nil || !lease.Touch() {
		return err
	}

	log.Printf("restoring staged session from its prefill checkpoint (%d emitted tokens)", len(delivered))
	if err := c.process.Restart(ctx); err != nil {
		return fmt.Errorf("restart staged workers for checkpoint recovery: %w", err)
	}
	wire.Restore = true
	wire.ReplayTokens = delivered
	return c.stream(ctx, wire, emit)
}

func (c *Client) stream(ctx context.Context, request workerRequest, handle func(workerEvent) error) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return fmt.Errorf("%w: connect: %w", errWorkerConnection, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return fmt.Errorf("%w: send request: %w", errWorkerConnection, err)
	}

	events := bufio.NewScanner(conn)
	events.Buffer(make([]byte, 4096), 1<<20)
	for events.Scan() {
		var event workerEvent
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
		return fmt.Errorf("%w: read stream: %w", errWorkerConnection, err)
	}
	return errWorkerConnection
}
