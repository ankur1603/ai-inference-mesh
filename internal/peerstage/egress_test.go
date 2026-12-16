package peerstage

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestEgressAcknowledgesBeforeWritingResult(t *testing.T) {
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
	go func() {
		if _, _, err := expectFrame(worker, "forward"); err != nil {
			workerResult <- err
			return
		}
		workerResult <- writeFrame(worker, frame{Kind: "result", Token: 42}, nil)
	}()
	server := stageServer{info: stageInfo{Rank: 2, Stages: 3, Hidden: 1}}
	session := stageSession{ctx: context.Background(), control: control, local: local}
	serverResult := make(chan error, 1)
	go func() { serverResult <- server.drive(&session, incoming, false) }()

	if err := writeFrame(upstream, frame{Kind: "activation", Count: 1}, make([]byte, 4)); err != nil {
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
