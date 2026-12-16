package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const defaultManagedLauncher = "scripts/cluster-portal/mesh_portal.py"

type managedClusterRow struct {
	Name, State, Status, URL, Path, Label, Role, Token string
	Online, Busy                                       bool
	Tools                                              clusterToolLinks
}

func (r managedClusterRow) Control() clusterControl {
	return clusterControl{Path: r.Path, Label: r.Label, Token: r.Token, State: r.State}
}

type managedClusterList struct {
	Token string
	Rows  []managedClusterRow
}

type clusterToolLinks struct {
	Catalog, Members, Grafana, API, Metrics, OTLP, Logs string
	Prometheus, Tempo                                   string
	Coverage                                            string `json:"status"`
}

type managedWorkers struct {
	Message, Model, Error, Log string
	Options                    []string
	Pending                    bool
}

type managedClusterDetails struct {
	managedClusterRow
	Description string
	DeleteURL   string `json:"delete_url"`
	StartupLog  string `json:"startup_log"`
	Workers     *managedWorkers
}

func (d managedClusterDetails) Control() clusterControl {
	control := d.managedClusterRow.Control()
	control.Details = true
	return control
}

var errManagedClusterNotFound = errors.New("This saved cluster is unavailable.")

type managedClusters struct {
	client    *http.Client
	proxy     http.Handler
	transport *http.Transport
	command   *exec.Cmd
	done      chan error
	dir       string
}

func openManagedClusters(ctx context.Context, python, script string) (*managedClusters, error) {
	dir, err := os.MkdirTemp("", "mesh-admin-")
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "s")
	command := exec.Command(python, script, "portal", "--socket", socket)
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	if err := command.Start(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait(); close(done) }()

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
		ResponseHeaderTimeout: 10 * time.Second,
	}
	target := &url.URL{Scheme: "http", Host: "localhost:1"}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
		},
	}
	clusters := &managedClusters{
		client: &http.Client{Transport: transport, Timeout: 2 * time.Second},
		proxy:  proxy, transport: transport, command: command, done: done, dir: dir,
	}
	timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	retry := time.NewTicker(75 * time.Millisecond)
	defer retry.Stop()
	for {
		if _, err := clusters.list(timeout); err == nil {
			return clusters, nil
		}
		select {
		case err := <-done:
			clusters.close()
			if err == nil {
				err = errors.New("launcher exited")
			}
			return nil, err
		case <-timeout.Done():
			clusters.close()
			return nil, fmt.Errorf("waiting for the managed cluster service: %w", timeout.Err())
		case <-retry.C:
		}
	}
}

func (c *managedClusters) list(ctx context.Context) (managedClusterList, error) {
	var list managedClusterList
	err := c.read(ctx, "/entries", &list)
	for i := range list.Rows {
		list.Rows[i].Token = list.Token
	}
	return list, err
}

func (c *managedClusters) details(ctx context.Context, state string) (managedClusterDetails, error) {
	var details managedClusterDetails
	err := c.read(ctx, "/entry?"+url.Values{"state": {state}}.Encode(), &details)
	return details, err
}

func (c *managedClusters) read(ctx context.Context, path string, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:1"+path, nil)
	if err != nil {
		return err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(result)
	case http.StatusNotFound:
		return errManagedClusterNotFound
	default:
		return fmt.Errorf("managed cluster service: %s", response.Status)
	}
}

func (c *managedClusters) close() {
	c.transport.CloseIdleConnections()
	defer os.RemoveAll(c.dir)
	select {
	case <-c.done:
		return
	default:
	}
	_ = c.command.Process.Signal(os.Interrupt)
	select {
	case <-c.done:
	case <-time.After(60 * time.Second):
		_ = c.command.Process.Kill()
		<-c.done
	}
}
