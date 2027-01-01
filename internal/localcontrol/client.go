package localcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"
)

type request struct{ Action, Mesh, Token string }
type response struct {
	OK    bool
	Token string
}
type Client struct {
	Path string
	UID  uint32
}

var ErrDenied = errors.New("shared connection unavailable or operation rejected")

func (c Client) Call(ctx context.Context, action, mesh, token string) (string, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.Path)
	if err != nil {
		return "", ErrDenied
	}
	defer conn.Close()
	u, ok := conn.(*net.UnixConn)
	if !ok || !authorized(u, c.UID) {
		return "", ErrDenied
	}
	_ = u.SetDeadline(time.Now().Add(12 * time.Second))
	stop := context.AfterFunc(ctx, func() { u.Close() })
	defer stop()
	raw, err := json.Marshal(request{action, mesh, token})
	if err != nil || len(raw) > 1024 {
		return "", ErrDenied
	}
	if _, err = u.Write(raw); err != nil || u.CloseWrite() != nil {
		return "", ErrDenied
	}
	var out response
	if json.NewDecoder(io.LimitReader(u, 1024)).Decode(&out) != nil || !out.OK || (action == "preflight" && out.Token == "") {
		return "", ErrDenied
	}
	return out.Token, nil
}
