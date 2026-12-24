package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/peerstage"
)

func runRelay(args []string) error {
	flags := flag.NewFlagSet("mesh relay", flag.ContinueOnError)
	state := flags.String("cluster-state", "", "trusted cluster descriptor state")
	listen := flags.String("listen", "/ip4/0.0.0.0/tcp/41002", "public libp2p multiaddress")
	seeds := flags.String("discovery-seeds", "", "other reachable discovery peers")
	source := flags.String("catalog-source", "", "optional signed catalog to republish")
	ca := flags.String("peer-ca", "", "enrollment CA certificate")
	cert := flags.String("peer-cert", "", "relay's enrolled peer certificate")
	key := flags.String("peer-key", "", "relay's enrolled peer private key")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *state == "" || flags.NArg() != 0 {
		return errors.New("provide -cluster-state")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	lock, err := portalLock(ctx, *state, ".relay.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	store, err := cluster.OpenStore(*state)
	if err != nil {
		return err
	}
	desc := store.Descriptor
	credentials, err := peerstage.LoadCredentials(*ca, *cert, *key)
	if err != nil {
		return err
	}
	defer credentials.Close()
	peerKey, err := credentials.MembershipKey(desc.Body.ID)
	if err != nil {
		return err
	}
	proof, verify := credentials.DiscoveryProof(desc.Body.ID)
	node, err := discovery.Open(ctx, discovery.Config{
		Cluster: desc.Body.ID, Listen: *listen, Identity: filepath.Join(*state, "relay.identity"),
		Seeds: append(splitSeeds(*seeds), desc.Body.Seeds...), CatalogValidator: desc, ServeRelay: true,
		PeerKey: peerKey, Membership: &discovery.Membership{Certificate: proof, Verify: verify, CanServe: credentials.CanServe},
	})
	if err != nil {
		return err
	}
	defer node.Close()
	store.Sync(ctx, node, *source)
	return nil
}
