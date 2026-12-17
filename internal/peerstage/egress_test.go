package peerstage

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestEgressAcknowledgesBeforeWritingResult(t *testing.T) {
	t.Run("Float32", func(t *testing.T) { testEgressAcknowledgement(t, false) })
	t.Run("packed BF16", func(t *testing.T) { testEgressAcknowledgement(t, true) })
}

func testEgressAcknowledgement(t *testing.T, packed bool) {
	upstream, incoming := net.Pipe()
	requester, control := net.Pipe()
	worker, local := net.Pipe()
	conns := []net.Conn{upstream, incoming, requester, control, worker, local}
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()
	for _, conn := range []net.Conn{upstream, requester, worker} {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	}

	workerResult := make(chan error, 1)
	raw := []byte{0, 0, 128, 63}
	go func() {
		message, data, err := expectFrame(worker, "forward")
		if err != nil {
			workerResult <- err
			return
		}
		if message.Packed || !bytes.Equal(data, raw) {
			workerResult <- errors.New("runtime did not receive the original Float32 payload")
			return
		}
		workerResult <- writeFrame(worker, frame{Kind: "result", Token: 42}, nil)
	}()
	server := stageServer{info: stageInfo{Rank: 2, Stages: 3, Hidden: 1}}
	session := stageSession{ctx: context.Background(), control: control, local: local}
	serverResult := make(chan error, 1)
	go func() { serverResult <- server.drive(&session, incoming, false) }()

	wire := raw
	if packed {
		wire = raw[2:]
	}
	if err := writeFrame(upstream, frame{Kind: "activation", Count: 1, Packed: packed}, wire); err != nil {
		t.Fatal(err)
	}
	if _, _, err := expectFrame(upstream, "ack"); err != nil {
		t.Fatal(err)
	}
	result, _, err := expectFrame(requester, "result")
	if err != nil || result.Token != 42 {
		t.Fatalf("result = %+v, error = %v", result, err)
	}
	if err := <-workerResult; err != nil {
		t.Fatal(err)
	}
	_ = upstream.Close()
	<-serverResult
}
