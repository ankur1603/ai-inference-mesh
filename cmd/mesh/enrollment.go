package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"ai-inference-mesh/internal/catalogui"
	"ai-inference-mesh/internal/cluster"
	"ai-inference-mesh/internal/discovery"
	"ai-inference-mesh/internal/enrollment"
	"ai-inference-mesh/internal/filelock"
	"ai-inference-mesh/internal/localapi"
	"ai-inference-mesh/internal/wgservice"
)

func portalLock(ctx context.Context, dir, name string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := filelock.Acquire(ctx, file); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func runJoinPortal(dir, listen string, wan bool) error {
	runtimes, err := readRuntimes()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pages := &joinedCatalog{}
	join, closeJoin, err := openJoin(ctx, joinOptions{dir: dir, connected: pages.attach, wan: wan, stageRuntime: runtimes.automatic()})
	if err != nil {
		return err
	}
	defer closeJoin()
	admin, err := loadPortalAdmin(dir)
	if err != nil {
		return err
	}
	handler := meshPages(pages, admin.protect(join), admin.protect(catalogui.JoinPortal(dir)), nil, "")
	return serveAt(ctx, listen, "cluster join portal", "/enroll", handler, nil)
}

type joinOptions struct {
	dir, clusterID       string
	metrics, metricsHost string
	connected            workerConnection
	wan, legacyDirect    bool
	runtimeOptions       catalogui.RuntimeOptions
	stageRuntime         installedRuntime
	advertiseQUIC        string
	quicPort             int
	tunnel               *wgservice.Companion
}

func openJoin(ctx context.Context, options joinOptions) (http.Handler, func(), error) {
	lock, err := portalLock(ctx, options.dir, ".join-portal.lock")
	if err != nil {
		return nil, nil, fmt.Errorf("join portal state: %w", err)
	}
	if options.runtimeOptions == nil {
		options.runtimeOptions = runtimeOptions(ctx, options.stageRuntime)
	}
	join, stopWorker, err := catalogui.EnrollmentJoinWithRuntimes(ctx, options.dir, options.clusterID, options.launch, options.tunnel, options.runtimeOptions)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	return join, func() { stopWorker(); lock.Close() }, nil
}

func (o joinOptions) launch(ctx context.Context, job enrollment.Job) (catalogui.EnrolledWorker, error) {
	bind := net.IPv4zero
	enrolled := net.ParseIP(job.Status.IP)
	wireGuard := job.Invite.Body.WireGuard
	if wireGuard {
		if o.advertiseQUIC != "" {
			return catalogui.EnrolledWorker{}, errors.New("this WireGuard cluster requires the tunnel address inside the worker host")
		}
		if !cluster.ValidWireGuardIP(job.Status.IP) {
			return catalogui.EnrolledWorker{}, errWireGuardIP
		}
		if !ipCanBind(enrolled) {
			return catalogui.EnrolledWorker{}, enrollment.ErrTunnelNotReady
		}
		bind = enrolled
	} else if enrolled != nil && enrolled.To4() == nil {
		bind = net.IPv6zero
	}
	config := managedWorkerConfig(o.dir, bind, 0, job.Invite.Body.Seeds, o.wan && !wireGuard)
	if wireGuard {
		config.discovery.DiscoverLAN = false
		config.discovery.RecoverOnNetworkChange = true
	}
	if o.advertiseQUIC != "" {
		config.discovery.ListenQUIC = fmt.Sprintf("/ip4/0.0.0.0/udp/%d/quic-v1", o.quicPort)
		config.discovery.AdvertiseQUIC = o.advertiseQUIC
		config.discovery.DiscoverLAN = false
	}
	resources := job.Resources()
	rt, err := o.stageRuntime.preferred(resources.Runtime)
	if err != nil {
		return catalogui.EnrolledWorker{}, err
	}
	execution := managedRuntimeConfig(o.dir, resources.DiskMiB, resources.WeightsMiB, resources.CPUThreads, rt)
	if o.legacyDirect && !wireGuard {
		ip := net.ParseIP(job.Status.IP)
		if ip == nil {
			return catalogui.EnrolledWorker{}, errors.New("worker certificate has no usable address")
		}
		config = managedWorkerConfig(o.dir, ip, 0, job.Invite.Body.Seeds, false)
		config.memberStreams, config.discovery.DiscoverLAN = false, false
		execution.listen = net.JoinHostPort(ip.String(), "0")
	}
	config.metrics, config.metricsHost = o.metrics, o.metricsHost
	var current atomic.Pointer[workerNode]
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- config.runAutomatic(ctx, execution, func(ctx context.Context, worker workerNode, cache func() map[string]string) (func(), error) {
			detach := func() {}
			if o.connected != nil {
				var err error
				detach, err = o.connected(ctx, worker, cache)
				if err != nil {
					return nil, err
				}
			}
			current.Store(&worker)
			return func() { current.Store(nil); detach() }, nil
		})
	}()
	return catalogui.EnrolledWorker{Done: done, Update: func(previous, next enrollment.Job) bool {
		worker := current.Load()
		if worker == nil || ctx.Err() != nil || next.Status.State != enrollment.Approved ||
			previous.Invite.Body.WireGuard != next.Invite.Body.WireGuard || previous.Status.IP != next.Status.IP ||
			!bytes.Equal(previous.Status.Certificate, next.Status.Certificate) {
			return false
		}
		old, updated := previous.Resources(), next.Resources()
		if old.Runtime != updated.Runtime || old.DiskMiB != updated.DiskMiB || old.WeightsMiB != updated.WeightsMiB {
			return false
		}
		if !slices.Equal(previous.Invite.Body.Seeds, next.Invite.Body.Seeds) {
			if o.wan && !wireGuard {
				return false // Relay reservations use the seed addresses.
			}
			seeds := slices.Concat(next.Invite.Body.Seeds, worker.store.Descriptor.Body.Seeds)
			if err := worker.node.ReplaceSeeds(seeds); err != nil {
				return false
			}
		}
		return old.CPUThreads == updated.CPUThreads ||
			(worker.control != nil && worker.control.applyCPU(workerThreads(updated.CPUThreads)))
	}}, nil
}

func managedWorkerConfig(dir string, ip net.IP, port int, seeds []string, wan bool) workerNodeConfig {
	family := "ip6"
	if ip.To4() != nil {
		family = "ip4"
	}
	host, _ := os.Hostname()
	if len(host) > 80 {
		host = ""
	}
	config := workerNodeConfig{state: dir, host: host, memberStreams: true,
		ca: filepath.Join(dir, enrollment.PeerCA), cert: filepath.Join(dir, enrollment.PeerCert), key: filepath.Join(dir, enrollment.PeerKey),
		discovery: discovery.Config{Listen: "/" + family + "/" + ip.String() + "/tcp/" + strconv.Itoa(port),
			ListenQUIC: "/" + family + "/" + ip.String() + "/udp/0/quic-v1", Seeds: seeds, DiscoverLAN: !wan}}
	if wan {
		config.discovery.RelaySeeds = seeds
	}
	return config
}

func managedRuntimeConfig(dir string, disk, weights int64, threads int, rt installedRuntime) workerRuntimeConfig {
	return workerRuntimeConfig{stageRuntime: rt, stageCache: filepath.Join(dir, "stage-cache"),
		disk: disk << 20, weights: weights << 20, threads: workerThreads(threads), managedCache: true}
}

func workerThreads(threads int) int {
	if threads <= 0 {
		return max(1, runtime.NumCPU()/2)
	}
	return threads
}

func enrollmentFlags(flags *flag.FlagSet, dir *string) func() error {
	admin := flags.String("listen", "127.0.0.1:8092", "local administration portal")
	listen := flags.String("enroll-listen", "127.0.0.1:8093", "HTTPS enrollment listener")
	endpoint := flags.String("enroll-url", "", "reachable HTTPS enrollment origin")
	mode := flags.String("mode", "private", "private approval or public automatic enrollment")
	seeds := flags.String("discovery-seeds", "", "comma-separated discovery seed multiaddresses")
	ca := flags.String("peer-ca", "", "certificate for the cluster's existing CA")
	key := flags.String("peer-ca-key", "", "private key for the cluster's existing CA")
	return func() error {
		if *endpoint == "" {
			return errors.New("provide -enroll-url with the reachable HTTPS origin")
		}
		return serveEnrollment(*dir, *admin, *listen, *endpoint, *mode, *ca, *key, splitSeeds(*seeds))
	}
}

func loadEnrollmentCA(dir, certPath, keyPath string) ([]byte, []byte, error) {
	if (certPath == "") != (keyPath == "") {
		return nil, nil, errors.New("provide both -peer-ca and -peer-ca-key")
	}
	if certPath != "" {
		cert, err := os.ReadFile(certPath)
		if err != nil {
			return nil, nil, err
		}
		key, err := os.ReadFile(keyPath)
		return cert, key, err
	}
	path := filepath.Join(dir, "authority.json")
	var saved struct{ Cert, Key []byte }
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &saved)
		return saved.Cert, saved.Key, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	saved.Cert, saved.Key, err = enrollment.CreateAuthority("Mesh peer CA")
	if err != nil {
		return nil, nil, err
	}
	raw, err = json.Marshal(saved)
	if err != nil {
		return nil, nil, err
	}
	return saved.Cert, saved.Key, cluster.WritePrivate(path, raw)
}

func enrollmentInvite(dir, author, endpoint, mode string, ca []byte, seeds []string, desc cluster.Descriptor, now time.Time, network cluster.InviteNetwork) (cluster.Invite, []byte, error) {
	path := filepath.Join(dir, "cluster.mesh-invite")
	if len(seeds) == 0 {
		seeds = desc.Body.Seeds
	}
	var invite cluster.Invite
	if raw, err := os.ReadFile(path); err == nil {
		current, _, err := cluster.ParseInvite(raw, desc.Body.ID, now)
		if err == nil && current.Body.Endpoint == endpoint && current.Body.Mode == mode && current.Body.WireGuard == network.WireGuard &&
			bytes.Equal(current.Body.CA, ca) && slices.Equal(current.Body.Seeds, seeds) {
			currentURL, _ := current.DiscoveryURL(desc.Body.ID)
			if current.Body.Directory == network.Directory && currentURL == network.PublicDirectoryURL {
				return current, raw, nil
			}
			current.Body.Directory = network.Directory
			invite, err = current.WithPublicDirectory(author, desc, network.PublicDirectoryURL, now)
			if err != nil {
				return invite, nil, err
			}
		}
	}
	if invite.Body.Token == "" {
		var err error
		invite, err = cluster.NewNetworkInvite(author, endpoint, mode, ca, seeds, now.Add(7*24*time.Hour), network)
		if err != nil {
			return invite, nil, err
		}
	}
	raw, err := json.MarshalIndent(invite, "", "  ")
	if err != nil {
		return invite, nil, err
	}
	if len(raw) > cluster.MaxInviteBytes {
		return invite, nil, errors.New("signed invite is too large")
	}
	return invite, raw, cluster.WritePrivate(path, raw)
}

type enrollmentConfig struct {
	managedDir                                      string
	author, listen, endpoint, mode, caPath, keyPath string
	seeds                                           []string
	publicDirectory                                 func() (string, error)
	wireGuard                                       bool
	directory                                       func() (cluster.WireGuardDirectory, error)
	grantDays                                       func() int
	devices                                         catalogui.MemberDevices
	onIssuer                                        func(*enrollment.Issuer)
}

func serveEnrollment(author, admin, listen, endpoint, mode, caPath, keyPath string, seeds []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	members, closeIssuer, err := openIssuer(ctx, enrollmentConfig{
		author: author, listen: listen, endpoint: endpoint, mode: mode, caPath: caPath, keyPath: keyPath, seeds: seeds,
	}, "")
	if err != nil {
		return err
	}
	defer closeIssuer()
	auth, err := loadPortalAdmin(author)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /terms", catalogui.ServeTerms)
	mux.Handle("/", auth.protect(members))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/members", http.StatusSeeOther)
	})
	return serveAt(ctx, admin, "enrollment admin", "/members", localapi.LoopbackOnly(mux), nil)
}

func openIssuerState(ctx context.Context, config enrollmentConfig) (*enrollment.Issuer, cluster.Descriptor, cluster.Invite, enrollment.Authority, func(), error) {
	author, endpoint, mode := config.author, config.endpoint, config.mode
	desc, err := cluster.ReadDescriptor(author)
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	if err := cluster.RequireAuthor(author, desc); err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	dir := filepath.Join(author, "enrollment")
	lock, err := portalLock(ctx, dir, ".issuer.lock")
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, fmt.Errorf("enrollment portal state: %w", err)
	}
	var keepLock bool
	defer func() {
		if !keepLock {
			lock.Close()
		}
	}()
	ca, key, err := loadEnrollmentCA(dir, config.caPath, config.keyPath)
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	authority, err := enrollment.NewAuthority(ca, key)
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	renew := func(now time.Time) (cluster.Invite, []byte, error) {
		network := cluster.InviteNetwork{WireGuard: config.wireGuard}
		if config.publicDirectory != nil {
			var err error
			network.PublicDirectoryURL, err = config.publicDirectory()
			if err != nil {
				return cluster.Invite{}, nil, err
			}
		}
		if network.WireGuard && config.directory != nil {
			var err error
			network.Directory, err = config.directory()
			if err != nil {
				return cluster.Invite{}, nil, err
			}
		}
		return enrollmentInvite(dir, author, endpoint, mode, ca, config.seeds, desc, now, network)
	}
	invite, raw, err := renew(time.Now())
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	issuer, err := enrollment.OpenOwnerIssuer(invite, authority, dir, config.managedDir)
	if err != nil {
		return nil, cluster.Descriptor{}, cluster.Invite{}, enrollment.Authority{}, nil, err
	}
	issuer.ManageInvites(raw, renew)
	issuer.GrantDays = config.grantDays
	keepLock = true
	return issuer, desc, invite, authority, func() { lock.Close() }, nil
}

func openIssuer(ctx context.Context, config enrollmentConfig, clusterPage string) (http.Handler, func(), error) {
	author, endpoint, mode := config.author, config.endpoint, config.mode
	issuer, desc, invite, authority, release, err := openIssuerState(ctx, config)
	if err != nil {
		return nil, nil, err
	}
	keepLock := false
	defer func() {
		if !keepLock {
			release()
		}
	}()
	origin, _ := url.Parse(invite.Body.Endpoint)
	cert, err := authority.ServerCertificate(origin.Hostname())
	if err != nil {
		return nil, nil, err
	}
	var certMu sync.Mutex
	getCertificate := func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		certMu.Lock()
		defer certMu.Unlock()
		if cert.Leaf == nil || time.Until(cert.Leaf.NotAfter) <= time.Hour {
			next, err := authority.ServerCertificate(origin.Hostname())
			if err != nil {
				return nil, err
			}
			cert = next
		}
		current := cert
		return &current, nil
	}
	listener, err := net.Listen("tcp", config.listen)
	if err != nil {
		return nil, nil, err
	}
	server := &http.Server{Handler: issuer.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: getCertificate}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(tls.NewListener(listener, server.TLSConfig)); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("peer enrollment listener: %v", err)
		}
	}()
	keepLock = true
	recovery, stopRecovery := context.WithCancel(ctx)
	recoveryDone := make(chan struct{})
	if config.wireGuard {
		go func() {
			defer close(recoveryDone)
			issuer.RunGatewayRenewals(recovery)
		}()
	} else {
		close(recoveryDone)
	}
	if config.onIssuer != nil {
		config.onIssuer(issuer)
	}
	log.Printf("%s enrollment at %s, cluster ID %s", mode, endpoint, desc.Body.ID)
	config.devices.WireGuard = config.wireGuard
	if config.wireGuard && config.managedDir != "" {
		setup := enrollment.OwnerSetup(config.managedDir, invite.Body.Directory)
		config.devices.NetworkHealth = func(ctx context.Context) catalogui.NetworkHealth {
			var health catalogui.NetworkHealth
			if lease, err := readOwnerLease(config.managedDir); err == nil && lease.IP == origin.Hostname() && lease.Authority == setup.Directory.AuthorityKey {
				health.OwnerExpiry = lease.Expires
			}
			health.Peers, _ = setup.PeerHealth(ctx)
			return health
		}
	}
	return catalogui.EnrollmentAdmin(issuer, desc, mode, clusterPage, config.devices, author), func() {
		stopRecovery()
		<-recoveryDone
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			server.Close()
		}
		<-done
		release()
	}, nil
}
