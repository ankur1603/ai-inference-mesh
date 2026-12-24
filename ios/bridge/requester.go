package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"ai-inference-mesh/internal/bundle"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/inference"
	"ai-inference-mesh/internal/peerstage"
)

type requesterReply struct {
	Models []string `json:"models,omitempty"`
	Text   string   `json:"text,omitempty"`
	Error  string   `json:"error,omitempty"`
}

//export MeshRequesterQuery
func MeshRequesterQuery(dir, model, prompt *C.char) *C.char {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	reply, err := queryMesh(ctx, C.GoString(dir), C.GoString(model), C.GoString(prompt))
	if err != nil {
		reply.Error = err.Error()
	}
	raw, _ := json.Marshal(reply)
	return C.CString(string(raw))
}

func queryMesh(ctx context.Context, dir, alias, prompt string) (requesterReply, error) {
	var reply requesterReply
	if alias != "" && (strings.TrimSpace(prompt) == "" || len(prompt) > 16<<10) {
		return reply, errors.New("enter a prompt of up to 16 KiB")
	}
	member, err := enrollment.ReadMobile(dir)
	if err != nil {
		return reply, err
	}
	if member.State != enrollment.Approved || !member.RequesterOnly {
		return reply, errors.New("join the mesh with a requester invitation")
	}
	job, err := enrollment.ReadJob(dir)
	if err != nil {
		return reply, err
	}
	store, err := cluster.OpenStore(dir)
	if err != nil {
		return reply, err
	}
	creds, err := peerstage.LoadCredentials(filepath.Join(dir, enrollment.PeerCA),
		filepath.Join(dir, enrollment.PeerCert), filepath.Join(dir, enrollment.PeerKey))
	if err != nil {
		return reply, err
	}
	defer creds.Close()
	key, err := creds.MembershipKey(member.Cluster)
	if err != nil {
		return reply, err
	}
	certificate, verify := creds.DiscoveryProof(member.Cluster)
	node, err := discovery.Open(ctx, discovery.Config{
		Cluster: member.Cluster, Identity: filepath.Join(dir, "peer.identity"), PeerKey: key,
		Listen: "/ip4/127.0.0.1/tcp/0", Seeds: job.Invite.Body.Seeds, CatalogValidator: store.Descriptor,
		Membership:             &discovery.Membership{Certificate: certificate, Verify: verify, CanServe: creds.CanServe},
		RecoverOnNetworkChange: true,
	})
	if err != nil {
		return reply, err
	}
	defer node.Close()
	syncCtx, stop := context.WithCancel(ctx)
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		store.Sync(syncCtx, node, "")
	}()
	defer func() {
		stop()
		<-synced
	}()
	wait, stopWaiting := context.WithTimeout(ctx, 18*time.Second)
	defer stopWaiting()
	for {
		changed := store.Changed()
		if catalog, ok := store.Current(); ok {
			if alias == "" {
				for _, model := range catalog.Body.Models {
					if model.Capability == "" {
						reply.Models = append(reply.Models, model.Alias)
					}
				}
				return reply, nil
			}
			for _, model := range catalog.Body.Models {
				if model.Alias != alias || model.Capability != "" {
					continue
				}
				peers := creds.WithPeerStreams(node.WholeStreams(), node.StageStreams(), member.Cluster).
					WithStageServices(func(service string) peerstage.PeerStreams { return node.StageServiceStreams(service) })
				lookup := func(ctx context.Context, model, digest string, rank int) ([]string, error) {
					return node.Find(ctx, discovery.Stage{Model: model, Bundle: digest, Rank: rank})
				}
				initialLookup := func(ctx context.Context, model, digest string, rank int) ([]string, error) {
					// The catalog may already be on disk while the newly opened
					// discovery client is still connecting to its seeds.
					wait, stop := context.WithTimeout(ctx, 6*time.Second)
					defer stop()
					ticker := time.NewTicker(200 * time.Millisecond)
					defer ticker.Stop()
					for {
						addresses, err := lookup(wait, model, digest, rank)
						if len(addresses) > 0 || err != nil {
							return addresses, err
						}
						select {
						case <-wait.Done():
							return nil, ctx.Err()
						case <-ticker.C:
						}
					}
				}
				router := peerstage.NewCatalogRouter(alias, bundle.Manifest{Digest: model.Bundle, Stages: model.Stages},
					initialLookup, lookup, peers, "", 0)
				var output strings.Builder
				err := router.Generate(ctx, inference.Request{
					Messages: []inference.Message{{Role: "user", Content: prompt}}, MaxTokens: 256, TopP: 1,
				}, func(event inference.Event) error {
					if len(event.Text)+output.Len() > 64<<10 {
						return errors.New("the response exceeded the mobile output limit")
					}
					output.WriteString(event.Text)
					return nil
				})
				reply.Text = output.String()
				return reply, err
			}
			return reply, errors.New("the selected model is unavailable in this cluster")
		}
		select {
		case <-changed:
		case <-wait.Done():
			return reply, errors.New("the cluster model catalog is unavailable")
		}
	}
}
