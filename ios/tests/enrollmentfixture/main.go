// enrollmentfixture serves a temporary LAN cluster on loopback for the iOS test.
package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/peerstage"
)

func run() error {
	if len(os.Args) != 2 && len(os.Args) != 6 {
		return errors.New("usage: enrollmentfixture invite-output-path [bundle-manifest stage-manifest assignment-directory stage-url]")
	}
	dir, err := os.MkdirTemp("", "mesh-ios-enrollment-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	author := filepath.Join(dir, "author")
	desc, err := cluster.Create(author, "iOS test cluster", nil)
	if err != nil {
		return err
	}
	const stageModel = "ios-qwen3-fixture"
	stage := discovery.Stage{Model: stageModel, Rank: 1}
	if len(os.Args) == 6 {
		catalog, err := cluster.AddModel(author, stageModel, os.Args[2])
		if err != nil {
			return err
		}
		stage.Bundle = catalog.Body.Models[0].Bundle
	}
	ca, key, err := enrollment.CreateAuthority("iOS enrollment test")
	if err != nil {
		return err
	}
	authority, err := enrollment.NewAuthority(ca, key)
	if err != nil {
		return err
	}
	cert, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	peerCert, peerKey, err := authority.OwnerCredentials("iOS test owner", "127.0.0.1", desc.Body.ID, nil)
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{"ca.pem": ca, "peer.pem": peerCert, "peer.key": peerKey} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return err
		}
	}
	creds, err := peerstage.LoadCredentials(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "peer.pem"), filepath.Join(dir, "peer.key"))
	if err != nil {
		return err
	}
	defer creds.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	keyProof, err := creds.MembershipKey(desc.Body.ID)
	if err != nil {
		return err
	}
	certificate, verify := creds.DiscoveryProof(desc.Body.ID)
	node, err := discovery.Open(ctx, discovery.Config{
		Cluster: desc.Body.ID, Identity: filepath.Join(dir, "peer.identity"), PeerKey: keyProof,
		Listen: "/ip4/127.0.0.1/tcp/0", CatalogValidator: desc,
		Membership: &discovery.Membership{Certificate: certificate, Verify: verify, CanServe: creds.CanServe},
	})
	if err != nil {
		return err
	}
	defer node.Close()
	invite, err := cluster.NewInvite(author, "https://"+listener.Addr().String(), "private", ca, node.Addresses(), time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	issuer, err := enrollment.OpenIssuer(invite, authority, filepath.Join(dir, "issuer"))
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: issuer.Handler(), ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
	}
	defer server.Close()
	go server.Serve(tls.NewListener(listener, server.TLSConfig))
	peerAddress := make(chan string, 1)
	peerError := make(chan error, 1)
	svc := peerstage.WholeService{Model: "enrollment-peer", Digest: "fixture",
		Run: func(context.Context, inference.Request, func(inference.Event) error) error {
			return errors.New("fixture serves status only")
		},
	}
	go func() {
		peerError <- svc.Serve(ctx, "127.0.0.1:0", creds, func(address string) error {
			peerAddress <- address
			return nil
		})
	}()
	var address string
	select {
	case address = <-peerAddress:
	case err := <-peerError:
		return err
	case <-time.After(5 * time.Second):
		return errors.New("fixture Mesh peer did not start")
	}

	raw, err := json.Marshal(invite)
	if err != nil {
		return err
	}
	if err := os.WriteFile(os.Args[1], raw, 0600); err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"cluster": desc.Body.ID, "peer": address, "credentials": dir}); err != nil {
		return err
	}

	input := bufio.NewScanner(os.Stdin)
	if !input.Scan() || input.Text() != "approve-fixture" {
		return input.Err()
	}
	entries := issuer.Entries()
	if len(entries) != 1 || entries[0].Status.State != enrollment.Pending || entries[0].Request.Platform != "ios/arm64" {
		return errors.New("expected one pending iOS enrollment before owner approval")
	}
	if err := issuer.Decide(entries[0].ID, true); err != nil {
		return err
	}
	if len(os.Args) == 6 {
		request, err := x509.ParseCertificateRequest(entries[0].Request.CSR)
		if err != nil {
			return err
		}
		key, ok := request.PublicKey.(ed25519.PublicKey)
		if !ok {
			return errors.New("fixture device key is not Ed25519")
		}
		device := sha256.Sum256(key)
		manifest, err := os.ReadFile(os.Args[3])
		if err != nil {
			return err
		}
		assignment, err := cluster.IssueMobileStageAssignment(author, stageModel, hex.EncodeToString(device[:]), os.Args[5], manifest, nil, time.Now())
		if err != nil {
			return err
		}
		raw, err := json.Marshal(assignment)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(os.Args[4], "stage.assignment.json"), raw, 0600); err != nil {
			return err
		}
	}
	fmt.Println("approved")
	var mobile string
	for input.Scan() {
		switch input.Text() {
		case "stop":
			return nil
		case "find-mobile", "check-withdrawal":
			if stage.Bundle == "" {
				return errors.New("fixture has no mobile stage")
			}
			check, stop := context.WithTimeout(ctx, 5*time.Second)
			addresses, err := node.Find(check, stage)
			stop()
			if err != nil {
				return err
			}
			if len(addresses) > 1 {
				return fmt.Errorf("expected at most one mobile stage, found %v", addresses)
			}
			if len(addresses) == 1 {
				mobile = addresses[0]
				if input.Text() == "find-mobile" {
					fmt.Println(mobile)
				} else {
					fmt.Println("online")
				}
				continue
			}
			if input.Text() == "find-mobile" {
				fmt.Println("pending")
				continue
			}
			if mobile == "" {
				return errors.New("no previously discovered mobile stage to probe")
			}
			check, stop = context.WithTimeout(ctx, 2*time.Second)
			status := peerstage.Inspect(check, peerstage.StatusQuery{Model: stage.Model, Bundle: stage.Bundle, Stages: 3},
				func(_ context.Context, _, _ string, rank int) ([]string, error) {
					if rank == stage.Rank {
						return []string{mobile}, nil
					}
					return nil, nil
				}, creds)
			stop()
			if state := status.Stages[stage.Rank].State; state == "Ready" || state == "Busy" {
				fmt.Println("online")
			} else {
				fmt.Println("withdrawn")
			}
		}
	}
	return input.Err()
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
